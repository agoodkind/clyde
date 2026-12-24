package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

type listenerErrorResponse struct {
	Error struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func multiProviderConfig() config.AdapterConfig {
	cfg := baseConfig()
	tools := true
	vision := true
	cfg.Codex.Enabled = true
	cfg.Antigravity = config.AdapterAntigravity{
		Enabled:       true,
		BaseURL:       "http://localhost:1",
		ClientVersion: "1.2.3",
		ClientID:      "fixture-client",
		ClientSecret:  "fixture-secret",
		Project:       "fixture-project",
	}
	cfg.ModelProfiles["codex-profile"] = config.AdapterModelProfile{
		Contexts:         []config.AdapterModelProfileContext{{Name: "default", Tokens: 128000}},
		MaxOutputTokens:  8192,
		ReasoningEfforts: []config.AdapterReasoningEffort{EffortMedium},
		DefaultEffort:    EffortMedium,
		SupportsTools:    &tools,
		SupportsVision:   &vision,
	}
	cfg.ModelProfiles["gemini-profile"] = config.AdapterModelProfile{
		Contexts:         []config.AdapterModelProfileContext{{Name: "default", Tokens: 1000000}},
		MaxOutputTokens:  64000,
		ReasoningEfforts: []config.AdapterReasoningEffort{"high"},
		DefaultEffort:    "high",
		SupportsTools:    &tools,
		SupportsVision:   &vision,
	}
	cfg.Models["clyde-haiku-4.5-medium"] = config.AdapterModelDeclaration{
		Provider:  config.AdapterModelProviderAnthropic,
		WireModel: "claude-haiku-4-5-20251001",
		Profile:   "haiku",
		Advertise: true,
	}
	cfg.Models["clyde-codex-medium"] = config.AdapterModelDeclaration{
		Provider:  config.AdapterModelProviderCodex,
		WireModel: "gpt-5.3-codex",
		Profile:   "codex-profile",
		Advertise: true,
	}
	cfg.Models["clyde-gemini-high"] = config.AdapterModelDeclaration{
		Provider:  config.AdapterModelProviderAntigravity,
		WireModel: "gemini-4-neon-high",
		Profile:   "gemini-profile",
		Advertise: true,
	}

	return cfg
}

func fetchModels(t *testing.T, baseURL string) []string {
	t.Helper()

	resp, err := http.Get(baseURL + "/v1/models")
	if err != nil {
		t.Fatalf("GET %s/v1/models: %v", baseURL, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s/v1/models status=%d body=%s", baseURL, resp.StatusCode, body)
	}

	var decoded ModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		t.Fatalf("decode models response: %v", err)
	}

	ids := make([]string, 0, len(decoded.Data))
	for _, entry := range decoded.Data {
		ids = append(ids, entry.ID)
	}

	slices.Sort(ids)

	return ids
}

func doJSONRequest(
	t *testing.T,
	method string,
	url string,
	body string,
) (int, listenerErrorResponse) {
	t.Helper()

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}

	req, err := http.NewRequestWithContext(t.Context(), method, url, reader)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}

	var decoded listenerErrorResponse

	_ = json.Unmarshal(raw, &decoded)

	return resp.StatusCode, decoded
}

func TestCustomListenersFilterModelsRejectOmittedProvidersAndStampPort(t *testing.T) {
	defaultOpenAI := listenLoopback(t)
	defaultCursor := listenLoopback(t)
	customOpenAI := listenLoopback(t)
	customCursor := listenLoopback(t)

	cfg := multiProviderConfig()
	cfg.Port = listenerPort(t, defaultOpenAI)
	cfg.CursorIngressPort = listenerPort(t, defaultCursor)
	cfg.Listeners = map[string]config.AdapterListenerConfig{
		"personal_openai": {
			Port:    listenerPort(t, customOpenAI),
			Surface: config.AdapterIngressOpenAI,
			Logins: map[string]string{
				"antigravity": "personal",
				"codex":       "default",
			},
		},
		"work_cursor": {
			Port:    listenerPort(t, customCursor),
			Surface: config.AdapterIngressCursor,
			Logins: map[string]string{
				"codex": "work",
			},
		},
	}

	var mu sync.Mutex

	seenPorts := []int{}
	recordPort := func(ctx context.Context) (string, error) {
		if port, ok := authprofile.IngressPortFromContext(ctx); ok {
			mu.Lock()

			seenPorts = append(seenPorts, port)
			mu.Unlock()
		}

		return "fixture-token", nil
	}

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"antigravity": func(authprofile.ProfileID) (authprofile.TokenSource, error) {
				return authprofile.TokenSourceFunc(recordPort), nil
			},
			"codex": func(authprofile.ProfileID) (authprofile.TokenSource, error) {
				return authprofile.TokenSourceFunc(recordPort), nil
			},
			"anthropic": func(authprofile.ProfileID) (authprofile.TokenSource, error) {
				return authprofile.TokenSourceFunc(recordPort), nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			listenerPort(t, customOpenAI): {
				"antigravity": {"personal"},
				"codex":       {"default"},
			},
			listenerPort(t, customCursor): {
				"codex": {"work"},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			ReplyStore: testReplyStore(t),
			GetAuth: func(id adapterresolver.ProviderID) adapterprovider.AuthLookup {
				scoped := dispatcher.ProviderAuth(authprofile.ProviderKey(id.String()))
				if scoped == nil {
					return nil
				}

				return scoped
			},
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- srv.StartOnListeners(ctx, defaultOpenAI, defaultCursor, customOpenAI, customCursor)
	}()

	t.Cleanup(func() {
		cancel()

		select {
		case serveErr := <-done:
			if serveErr != nil {
				t.Errorf("StartOnListeners: %v", serveErr)
			}
		case <-time.After(3 * time.Second):
			t.Error("adapter listeners did not stop")
		}
	})

	allModels := []string{"clyde-codex-medium", "clyde-gemini-high", "clyde-haiku-4.5-medium"}
	if got := fetchModels(t, listenerURL(t, defaultOpenAI)); !slices.Equal(got, allModels) {
		t.Fatalf("default openai models = %v, want %v", got, allModels)
	}

	if got := fetchModels(t, listenerURL(t, defaultCursor)); !slices.Equal(got, allModels) {
		t.Fatalf("default cursor models = %v, want %v", got, allModels)
	}

	wantCustomOpenAI := []string{"clyde-codex-medium", "clyde-gemini-high"}
	if got := fetchModels(t, listenerURL(t, customOpenAI)); !slices.Equal(got, wantCustomOpenAI) {
		t.Fatalf("custom openai models = %v, want %v", got, wantCustomOpenAI)
	}

	wantCustomCursor := []string{"clyde-codex-medium"}
	if got := fetchModels(t, listenerURL(t, customCursor)); !slices.Equal(got, wantCustomCursor) {
		t.Fatalf("custom cursor models = %v, want %v", got, wantCustomCursor)
	}

	// Default listener exposes omitted-on-custom models.
	if status, _ := doJSONRequest(
		t,
		http.MethodGet,
		listenerURL(t, defaultOpenAI)+"/v1/models/clyde-haiku-4.5-medium",
		"",
	); status != http.StatusOK {
		t.Fatalf("default openai GET omitted model status = %d, want 200", status)
	}

	// Custom openai listener hides omitted provider in /v1/models/{id}.
	if status, env := doJSONRequest(
		t,
		http.MethodGet,
		listenerURL(t, customOpenAI)+"/v1/models/clyde-haiku-4.5-medium",
		"",
	); status != http.StatusNotFound || env.Error.Code != "model_not_found" {
		t.Fatalf("custom openai GET omitted model = %d %+v, want 404 model_not_found", status, env)
	}

	// Custom cursor listener returns HTTP 400 invalid_request_error for omitted models.
	if status, env := doJSONRequest(
		t,
		http.MethodGet,
		listenerURL(t, customCursor)+"/v1/models/clyde-gemini-high",
		"",
	); status != http.StatusBadRequest || env.Error.Type != "invalid_request_error" {
		t.Fatalf(
			"custom cursor GET omitted model = %d %+v, want 400 invalid_request_error",
			status,
			env,
		)
	}

	chatBody := `{"model":"clyde-haiku-4.5-medium","messages":[{"role":"user","content":"hi"}]}`
	responsesBody := `{"model":"clyde-haiku-4.5-medium","input":"hi"}`
	legacyBody := `{"model":"clyde-haiku-4.5-medium","prompt":"hi"}`
	anthropicBody := `{"model":"clyde-haiku-4.5-medium","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`

	rejectCases := []struct {
		name       string
		url        string
		body       string
		wantStatus int
		wantType   string
	}{
		{
			name:       "custom openai chat omitted provider",
			url:        listenerURL(t, customOpenAI) + "/v1/chat/completions",
			body:       chatBody,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
		},
		{
			name:       "custom openai responses omitted provider",
			url:        listenerURL(t, customOpenAI) + "/v1/responses",
			body:       responsesBody,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
		},
		{
			name:       "custom openai completions omitted provider",
			url:        listenerURL(t, customOpenAI) + "/v1/completions",
			body:       legacyBody,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
		},
		{
			name:       "custom openai anthropic messages omitted provider",
			url:        listenerURL(t, customOpenAI) + "/v1/messages",
			body:       anthropicBody,
			wantStatus: http.StatusBadRequest,
			wantType:   "",
		},
		{
			name:       "custom openai anthropic count_tokens omitted provider",
			url:        listenerURL(t, customOpenAI) + "/v1/messages/count_tokens",
			body:       anthropicBody,
			wantStatus: http.StatusBadRequest,
			wantType:   "",
		},
		{
			name:       "custom cursor chat omitted provider",
			url:        listenerURL(t, customCursor) + "/v1/chat/completions",
			body:       `{"model":"clyde-gemini-high","messages":[{"role":"user","content":"hi"}]}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
		},
		{
			name:       "custom cursor responses omitted provider",
			url:        listenerURL(t, customCursor) + "/v1/responses",
			body:       `{"model":"clyde-gemini-high","input":"hi"}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
		},
	}

	for _, tc := range rejectCases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				status, env := doJSONRequest(t, http.MethodPost, tc.url, tc.body)
				if status != tc.wantStatus {
					t.Fatalf("status = %d, want %d (error=%+v)", status, tc.wantStatus, env)
				}

				if tc.wantType != "" && env.Error.Type != tc.wantType {
					t.Fatalf(
						"error.type = %q, want %q (error=%+v)",
						env.Error.Type,
						tc.wantType,
						env,
					)
				}

				if !strings.Contains(env.Error.Message, "not exposed on adapter port") {
					t.Fatalf(
						"error.message = %q, want unexposed provider detail",
						env.Error.Message,
					)
				}
			},
		)
	}

	// Verify ConnContext stamps the exact custom listener TCP port into auth lookups.
	allowedBody := `{"model":"clyde-gemini-high","messages":[{"role":"user","content":"hi"}]}`

	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		listenerURL(t, customOpenAI)+"/v1/chat/completions",
		bytes.NewBufferString(allowedBody),
	)
	if err != nil {
		t.Fatalf("build allowed request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("allowed custom request: %v", err)
	}

	_ = resp.Body.Close()

	wantPort := listenerPort(t, customOpenAI)

	mu.Lock()
	gotPorts := slices.Clone(seenPorts)
	mu.Unlock()

	if !slices.Contains(gotPorts, wantPort) {
		t.Fatalf("auth lookup saw ports %v, want custom port %d", gotPorts, wantPort)
	}
}

func TestCustomListenerAddrsReturnsSortedResolvedAddrs(t *testing.T) {
	t.Parallel()

	srv := &Server{
		cfg: config.AdapterConfig{
			Host: "[::1]",
			Listeners: map[string]config.AdapterListenerConfig{
				"zeta":  {Port: 11438},
				"alpha": {Port: 11436},
			},
		},
	}

	got := srv.CustomListenerAddrs()

	want := []NamedListenerAddr{
		{Name: "alpha", Port: 11436, Addr: "[::1]:11436"},
		{Name: "zeta", Port: 11438, Addr: "[::1]:11438"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CustomListenerAddrs() = %+v, want %+v", got, want)
	}
}
