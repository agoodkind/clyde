package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/quota"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

type fixtureUsageProvider struct {
	provider.Provider
	calls int
}

type providerWithoutUsage struct{ provider.Provider }

func (*providerWithoutUsage) ID() resolver.ProviderID { return resolver.ProviderAnthropic }

func (p *fixtureUsageProvider) ID() resolver.ProviderID { return resolver.ProviderCodex }

func (p *fixtureUsageProvider) ReadUsage(ctx context.Context) (quota.UsageSnapshot, error) {
	p.calls++
	port, _ := authprofile.IngressPortFromContext(ctx)
	reset := time.Date(2099, 12, 25, 5, 5, 15, 0, time.UTC)
	used := 3.132755
	if port == 11437 {
		used = 100
	}

	return quota.UsageSnapshot{
		Windows: []quota.UsageWindow{
			{Duration: 7 * 24 * time.Hour, UsedPercent: 94.618211, ResetsAt: &reset},
			{Duration: 5 * time.Hour, UsedPercent: used},
		},
	}, nil
}

func TestAccountUsageByListener(t *testing.T) {
	srv, _ := newLoggingServer(t, config.LoggingConfig{})
	srv.token = "fixture"
	backend := &fixtureUsageProvider{}
	srv.providerRegistry.Register(backend)
	srv.providerRegistry.Register(&providerWithoutUsage{})
	srv.portPolicies = buildListenerPolicies(map[string]config.AdapterListenerConfig{
		"work":        {Port: 11436, Logins: map[string]string{"codex": "work"}},
		"personal":    {Port: 11437, Logins: map[string]string{"codex": "personal"}},
		"unsupported": {Port: 11438, Logins: map[string]string{"anthropic": "other"}},
	})

	request := func(port int, auth string) *httptest.ResponseRecorder {
		ctx := authprofile.WithIngressPort(t.Context(), port)
		ctx = context.WithValue(ctx, ingressLabelKey{}, srv.ingressLabelForPort(port))
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/usage/me", nil)
		req.Header.Set("Authorization", auth)
		response := httptest.NewRecorder()
		srv.mux.ServeHTTP(response, req)

		return response
	}

	for _, test := range []struct {
		port int
		auth string
	}{
		{11436, ""},
		{11434, "Bearer fixture"},
		{11438, "Bearer fixture"},
	} {
		response := request(test.port, test.auth)
		var rejected listenerErrorResponse
		if response.Code < 400 || json.Unmarshal(response.Body.Bytes(), &rejected) != nil ||
			rejected.Error.Message == "" {
			t.Fatalf("port %d returned %d: %s", test.port, response.Code, response.Body)
		}
	}

	if backend.calls != 0 {
		t.Fatal("an unauthorized, ambiguous or unsupported request queried an account")
	}

	srv.providerRegistry = provider.NewRegistry[dispatchContract]()
	srv.providerRegistry.Register(backend)
	srv.cfg.CursorIngressPort = 11435

	for _, port := range []int{11434, 11435, 11436, 11437} {
		response := request(port, "Bearer fixture")
		type window struct {
			Used    int    `json:"usedPercent"`
			Minutes int    `json:"windowDurationMins"`
			Reset   *int64 `json:"resetsAt"`
		}
		var got struct {
			RateLimits struct{ Primary, Secondary window } `json:"rateLimits"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &got) != nil {
			t.Fatalf("port %d returned %d: %s", port, response.Code, response.Body)
		}

		want := 3
		if port == 11437 {
			want = 100
		}

		first, second := got.RateLimits.Primary, got.RateLimits.Secondary
		if first.Used != want || first.Minutes != 300 || first.Reset != nil ||
			second.Used != 95 || second.Minutes != 10080 || second.Reset == nil ||
			*second.Reset != time.Date(2099, 12, 25, 5, 5, 15, 0, time.UTC).Unix() {
			t.Fatalf("port %d returned %s", port, response.Body)
		}
	}
}
