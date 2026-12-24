package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/logpolicy"
)

func TestClaudeAccountQuota(t *testing.T) {
	const (
		work     = 33001
		personal = 33002
		missing  = 33003
	)

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"anthropic": func(id authprofile.ProfileID) (authprofile.TokenSource, error) {
				if id == "missing" {
					return nil, errors.New("missing login")
				}

				return authprofile.TokenSourceFunc(func(context.Context) (string, error) {
					return "fixture-" + string(id), nil
				}), nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			work:     {"anthropic": {"work"}},
			personal: {"anthropic": {"personal"}},
			missing:  {"anthropic": {"missing"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := New(t.Context(), baseConfig(), config.LoggingConfig{}, Deps{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	srv.token = "fixture"
	srv.portPolicies = buildListenerPolicies(map[string]config.AdapterListenerConfig{
		"work":     {Port: work, Logins: map[string]string{"anthropic": "work"}},
		"personal": {Port: personal, Logins: map[string]string{"anthropic": "personal"}},
		"missing":  {Port: missing, Logins: map[string]string{"anthropic": "missing"}},
	})

	var calls atomic.Int32
	srv.httpClient.Transport = sdkTransport{handler: quotaExchange(t, &calls)}
	srv.registerAnthropicProvider(
		t.Context(),
		srv.cfg,
		Deps{
			GetAuth: func(id resolver.ProviderID) provider.AuthLookup {
				return dispatcher.ProviderAuth(authprofile.ProviderKey(id))
			},
		},
		srv.log,
		DefaultMaxConcurrent,
		logpolicy.PolicySet{},
	)

	request := func(port int) *httptest.ResponseRecorder {
		ctx := authprofile.WithIngressPort(t.Context(), port)
		ctx = context.WithValue(ctx, ingressLabelKey{}, srv.ingressLabelForPort(port))
		req := httptest.NewRequestWithContext(
			ctx,
			http.MethodGet,
			"/v1/usage/me?profile=default",
			nil,
		)
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("X-Account-ID", "other")
		recorder := httptest.NewRecorder()
		srv.mux.ServeHTTP(recorder, req)

		return recorder
	}

	var workers sync.WaitGroup

	for range 2 {
		workers.Go(func() {
			checkClaudeWindows(t, request(work), 69)
		})
		workers.Go(func() {
			checkClaudeWindows(t, request(personal), 25)
		})
	}

	workers.Wait()

	if response := request(missing); response.Code < 400 || calls.Load() != 2 {
		t.Fatalf(
			"missing login status %d, upstream calls %d, want an error and one call per usable login",
			response.Code,
			calls.Load(),
		)
	}
}

func quotaExchange(t *testing.T, calls *atomic.Int32) http.HandlerFunc {
	t.Helper()

	weekly, err := os.ReadFile("anthropic/testdata/weekly.json")
	if err != nil {
		t.Fatal(err)
	}

	both, err := os.ReadFile("anthropic/testdata/both.json")
	if err != nil {
		t.Fatal(err)
	}

	return func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		var data []byte
		switch req.Header.Get("Authorization") {
		case "Bearer fixture-work":
			data = weekly
		case "Bearer fixture-personal":
			data = both
		default:
			t.Error("unexpected login")
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		_, _ = w.Write(data)
	}
}

func checkClaudeWindows(t *testing.T, recorder *httptest.ResponseRecorder, weekly int) {
	t.Helper()

	type window struct {
		Used    int    `json:"usedPercent"`
		Minutes int    `json:"windowDurationMins"`
		Reset   *int64 `json:"resetsAt"`
	}
	var response struct {
		RateLimits struct{ Primary, Secondary *window } `json:"rateLimits"`
	}

	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil {
		t.Errorf("unexpected account usage status %d: %s", recorder.Code, recorder.Body)

		return
	}

	short, week := response.RateLimits.Primary, response.RateLimits.Secondary
	if week == nil || week.Minutes != 10080 || week.Used != weekly {
		t.Errorf("expected %d%% weekly usage, got %s", weekly, recorder.Body)

		return
	}

	if weekly == 69 {
		if short != nil || week.Reset == nil ||
			*week.Reset != time.Date(2099, 12, 25, 6, 0, 0, 0, time.UTC).Unix() {
			t.Errorf("expected only the account-wide weekly quota, got %s", recorder.Body)
		}

		return
	}

	if short == nil || short.Minutes != 300 || short.Used != 1 || short.Reset != nil ||
		week.Reset != nil {
		t.Errorf("expected both windows without reset times, got %s", recorder.Body)
	}
}
