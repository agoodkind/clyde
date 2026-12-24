package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

type quotaLogin struct {
	token string
	id    string
}

func (login *quotaLogin) Token(context.Context) (string, error) {
	return login.token, nil
}

func (login *quotaLogin) AccountToken(context.Context) (string, string, error) {
	return login.token, login.id, nil
}

func TestCodexQuotaByLogin(t *testing.T) {
	work := &quotaLogin{token: "first", id: "work-id"}
	personal := &quotaLogin{token: "second", id: "personal-id"}
	logins := map[authprofile.ProfileID]*quotaLogin{"work": work, "personal": personal}
	cfg := baseConfig()
	cfg.Codex.Enabled = true
	cfg.Codex.BaseURL = "https://example.invalid/responses"
	cfg.Listeners = map[string]config.AdapterListenerConfig{
		"work":     {Port: 12001, Logins: map[string]string{"codex": "work"}},
		"personal": {Port: 12002, Logins: map[string]string{"codex": "personal"}},
	}
	dispatch, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"codex": func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
				if logins[profile] == nil {
					t.Fatal("selected another login")
				}

				return logins[profile], nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			12001: {"codex": {"work"}},
			12002: {"codex": {"personal"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth: func(id resolver.ProviderID) provider.AuthLookup {
				if id == resolver.ProviderCodex {
					return dispatch.ProviderAuth("codex")
				}

				return nil
			},
		},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatal(err)
	}

	srv.token = "fixture"
	calls := 0
	var selected *quotaLogin
	upstream := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.String() != "https://example.invalid/backend-api/wham/usage" ||
			req.Header.Get("Authorization") != "Bearer "+selected.token ||
			req.Header.Get("ChatGPT-Account-ID") != selected.id {
			t.Fatal("wrong quota endpoint or account")
		}

		calls++
		_, _ = fmt.Fprintf(
			w,
			`{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":604800}}}`,
			51+calls,
		)
	})
	srv.httpClient.Transport = sdkTransport{handler: upstream}

	read := func(port int, login *quotaLogin, used int) {
		t.Helper()
		selected = login
		ctx := authprofile.WithIngressPort(t.Context(), port)
		ctx = context.WithValue(ctx, ingressLabelKey{}, srv.ingressLabelForPort(port))
		req := httptest.NewRequestWithContext(
			ctx,
			http.MethodGet,
			"/v1/usage/me?account=other",
			nil,
		)
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("ChatGPT-Account-ID", "other")
		resp := httptest.NewRecorder()
		srv.mux.ServeHTTP(resp, req)
		if used < 0 {
			if resp.Code < 400 {
				t.Fatal("missing identity returned a cached reading")
			}

			return
		}

		var got struct {
			RateLimits struct {
				Primary   *json.RawMessage
				Secondary struct {
					Used    int `json:"usedPercent"`
					Minutes int `json:"windowDurationMins"`
				}
			} `json:"rateLimits"`
		}
		if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &got) != nil ||
			got.RateLimits.Primary != nil || got.RateLimits.Secondary.Used != used ||
			got.RateLimits.Secondary.Minutes != 10080 {
			t.Fatalf("port %d returned %d: %s", port, resp.Code, resp.Body)
		}
	}
	read(12001, work, 52)
	read(12002, personal, 53)
	read(12001, work, 52)
	work.token = "updated"
	read(12001, work, 54)
	work.id = "other-work-id"
	read(12001, work, 55)
	work.token = ""
	read(12001, work, -1)
	work.token = "updated"
	work.id = ""
	read(12001, work, -1)
	read(12002, personal, 53)
	if calls != 4 {
		t.Fatalf("quota calls = %d, want 4", calls)
	}
}
