package antigravity

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/config"
)

const enabledExperiments = `{"flags":[
    {"name":"enable-prompt-cache-keep-alive","boolValue":true},
    {"name":"prompt_cache_keep_alive_max_pings","intValue":"3"}
]}`

func experimentProvider(t *testing.T, transport roundTripFunc) *Provider {
	t.Helper()

	backend, err := NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				Project:       "project",
				BaseURL:       "https://localhost",
				ClientVersion: "1.0.0",
			},
		},
		Auth:       staticBaselineTokenAuth("fixture"),
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}

	return backend
}

func TestKeepAliveExperimentPrecedence(t *testing.T) {
	const catalog = `{"models":{
        "enabled":{"model":"MODEL_A"},
        "disabled":{"modelExperiments":{"experiments":{"enable-prompt-cache-keep-alive":{"boolValue":false}}}},
        "overridden":{"modelExperiments":{"experiments":{
            "prompt_cache_keep_alive_max_pings":{"intValue":"2"},
            "claude-keepalive-stop-on-close":{"boolValue":true}
        }}},
        "ignored":{
            "modelExperiments":{"experiments":{"enable-prompt-cache-keep-alive":{"boolValue":true}}},
            "ignoreExperimentNames":["enable-prompt-cache-keep-alive"]
        },
        "zero":{"modelExperiments":{"experiments":{"prompt_cache_keep_alive_max_pings":{"intValue":"0"}}}}
    }}`

	calls := make(map[string]int)
	backend := experimentProvider(
		t,
		func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			calls[path]++

			var body string

			switch path {
			case listExperimentsPath:
				body = enabledExperiments
			case availableModelsPath:
				body = catalog
			case fetchUserInfoPath, retrieveUserQuotaSummaryPath, fetchAdminControlsPath:
				body = "{}"
			default:
				t.Fatalf("unexpected path %s", path)
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		},
	)

	identity := WireIdentity{HasRequestLabels: true}
	ctx := t.Context()
	backend.ensureSessionStartup(ctx, identity, "fixture", "account")
	if got := backend.resolveModelEnum(
		ctx,
		identity,
		"enabled",
		"fixture",
		"account",
	); got != "MODEL_A" {
		t.Fatalf("model enum = %q", got)
	}

	for model, want := range map[string]keepAlivePolicy{
		"enabled":    {maxPings: 3},
		"overridden": {maxPings: 2, stopOnClose: true},
		"disabled":   {},
		"ignored":    {},
		"zero":       {},
		"missing":    {},
	} {
		if got := backend.keepAlivePolicy(ctx, "fixture", "account", model, identity); got != want {
			t.Errorf("%s policy = %+v, want %+v", model, got, want)
		}
	}

	if calls[listExperimentsPath] != 1 || calls[availableModelsPath] != 1 {
		t.Fatalf("expected one account and model lookup, got %v", calls)
	}
}

func TestKeepAliveExperimentsRefreshPerAccount(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			flags := enabledExperiments
			models := `{"models":{"model":{}}}`
			backend := experimentProvider(
				t,
				func(req *http.Request) (*http.Response, error) {
					body := flags
					if req.URL.Path == availableModelsPath {
						body = models
					}

					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				},
			)

			check := func(account string, want int64) {
				t.Helper()

				policy := backend.keepAlivePolicy(
					t.Context(),
					"fixture",
					account,
					"model",
					WireIdentity{},
				)
				if policy.maxPings != want {
					t.Fatalf("%s max pings = %d, want %d", account, policy.maxPings, want)
				}
			}

			check("first", 3)
			flags = `{"flags":[]}`
			check("second", 0)
			check("first", 3)
			<-time.After(time.Minute)
			check("first", 0)

			flags = enabledExperiments
			models = `{"models":{"model":{"ignoreExperimentNames":["prompt_cache_keep_alive_max_pings"]}}}`
			<-time.After(time.Minute)
			check("first", 0)
			models = `{"models":{"model":{}}}`
			<-time.After(time.Minute)
			check("first", 3)
			flags = `{"flags":`
			<-time.After(time.Minute)
			check("first", 0)
		},
	)
}

func TestKeepAliveExperimentsShareRefresh(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			var calls atomic.Int32

			release := make(chan struct{})
			backend := experimentProvider(
				t,
				func(req *http.Request) (*http.Response, error) {
					calls.Add(1)

					body := `{"models":{"model":{}}}`
					if req.URL.Path == listExperimentsPath {
						<-release
						body = enabledExperiments
					}

					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				},
			)

			results := make(chan int64, 3)
			request := func(ctx context.Context) {
				results <- backend.keepAlivePolicy(
					ctx,
					"fixture",
					"account",
					"model",
					WireIdentity{},
				).maxPings
			}

			go request(t.Context())
			synctest.Wait()
			go request(t.Context())
			ctx, cancel := context.WithCancel(t.Context())
			go request(ctx)
			synctest.Wait()
			cancel()
			canceled := <-results
			close(release)

			if canceled != 0 || <-results != 3 || <-results != 3 || calls.Load() != 2 {
				t.Fatalf(
					"expected two shared lookups and one canceled caller, got %d calls",
					calls.Load(),
				)
			}
		},
	)
}
