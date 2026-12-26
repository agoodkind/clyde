package antigravity

import (
	"net/http"
	"testing"
)

func TestKeepAliveResolvesCatalogEnum(t *testing.T) {
	backend := experimentProvider(
		t,
		func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == availableModelsPath {
				return keepAliveResponse(
					`{"models":{"wire":{"model":"MODEL_CLAUDE","modelExperiments":{"experiments":{"prompt_cache_keep_alive_max_pings":{"intValue":"1"}}}}}}`,
				), nil
			}

			return keepAliveResponse(enabledExperiments), nil
		},
	)
	got := backend.keepAlivePolicy(t.Context(), "token", "login", "MODEL_CLAUDE", WireIdentity{})
	if got.maxPings != 1 {
		t.Fatalf("enum lookup allows %d pings, want 1", got.maxPings)
	}

	identity := WireIdentity{
		ModelEnums: map[string]string{"alias": "MODEL_CLAUDE", "other": "MODEL_GEMINI"},
	}
	if backend.keepAlivePolicy(t.Context(), "token", "login", "alias", identity).maxPings != 1 {
		t.Fatal("the learned model enum did not select the model override")
	}

	if backend.keepAlivePolicy(t.Context(), "token", "login", "other", identity).maxPings != 3 {
		t.Fatal("a known model without overrides must use account flags")
	}
}

func TestBusinessKeepAliveSettings(t *testing.T) {
	for track, path := range map[string]string{
		"business_licensed_enterprise":  "/v1beta/projects/project/locations/global:fetchConfig",
		"business_agent_platform_paygo": "/v1beta:fetchDefaultConfig",
	} {
		t.Run(
			track,
			func(t *testing.T) {
				calls := 0
				backend := experimentProvider(
					t,
					func(req *http.Request) (*http.Response, error) {
						calls++
						if req.Method != http.MethodGet || req.URL.Host != "localhost" ||
							req.URL.Path != path {
							t.Fatalf(
								"unexpected business configuration request %s %s",
								req.Method,
								req.URL,
							)
						}

						return keepAliveResponse(
							`{"experimentConfig":{"experimentFlags":[
					{"name":"enable-prompt-cache-keep-alive","boolValue":true},
					{"name":"prompt_cache_keep_alive_max_pings","intValue":"3"}]},
					"availableExperiences":[{"name":"wire","surfaceConfig":{"clientModelEnumName":"MODEL_TEST","modelExperiments":{"prompt_cache_keep_alive_max_pings":{"intValue":"1"}}}}]}`,
						), nil
					},
				)
				backend.aicodeBaseURL = "https://localhost"
				identity := WireIdentity{AicodeAccountTrack: track, HasRequestLabels: true}
				enum := backend.resolveModelEnum(t.Context(), identity, "wire", "token", "login")
				policy := backend.keepAlivePolicy(t.Context(), "token", "login", "wire", identity)
				if calls != 1 || enum != "MODEL_TEST" || policy.maxPings != 1 {
					t.Fatalf("got %d calls, enum %q, policy %+v", calls, enum, policy)
				}
			},
		)
	}
}

func TestKeepAliveAICodeExperiments(t *testing.T) {
	backend := experimentProvider(
		t,
		func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case listExperimentsPath:
				return keepAliveResponse(
					`{"flags":[{"name":"use-aicode-mendel","boolValue":true}]}`,
				), nil
			case availableModelsPath:
				return keepAliveResponse(`{"models":{"model":{"model":"MODEL_CLAUDE"}}}`), nil
			case fetchConfigPath:
				return keepAliveResponse(
					`{"experimentConfig":{"experimentFlags":[
             {"name":"enable-prompt-cache-keep-alive","boolValue":true},
             {"name":"prompt_cache_keep_alive_max_pings","intValue":"2"}]},
             "availableExperiences":[{"name":"model","surfaceConfig":{"clientModelEnumName":"MODEL_CLAUDE","modelExperiments":{"claude-keepalive-stop-on-close":{"boolValue":true}}}}]}`,
				), nil
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
			}

			return nil, http.ErrNotSupported
		},
	)
	backend.aicodeBaseURL = "https://localhost"
	got := backend.keepAlivePolicy(t.Context(), "token", "login", "model", WireIdentity{})
	if got.maxPings != 2 || !got.stopOnClose {
		t.Fatalf("AI Code policy = %+v, want 2 pings and stop on close", got)
	}
}

func TestKeepAliveUsesCodeAssistWhenAIConfigUnavailable(t *testing.T) {
	backend := experimentProvider(
		t,
		func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case listExperimentsPath:
				return keepAliveResponse(
					`{"flags":[
				{"name":"use-aicode-mendel","boolValue":true},
				{"name":"enable-prompt-cache-keep-alive","boolValue":true},
				{"name":"prompt_cache_keep_alive_max_pings","intValue":"1"}
			]}`,
				), nil
			case availableModelsPath:
				return keepAliveResponse(`{"models":{"model":{"model":"MODEL_CLAUDE"}}}`), nil
			case fetchConfigPath:
				response := keepAliveResponse("")
				response.StatusCode = http.StatusServiceUnavailable

				return response, nil
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
			}

			return nil, http.ErrNotSupported
		},
	)
	backend.aicodeBaseURL = "https://localhost"
	policy := backend.keepAlivePolicy(t.Context(), "token", "login", "model", WireIdentity{})
	if policy.maxPings != 1 {
		t.Fatalf("expected Code Assist fallback, got %+v", policy)
	}
}
