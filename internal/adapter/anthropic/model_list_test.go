package anthropic

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"goodkind.io/clyde/internal/adapter/modeldiscovery"
)

type modelListRequest struct {
	path          string
	limit         string
	afterID       string
	authorization string
	version       string
	beta          string
}

type modelListServer struct {
	mu       sync.Mutex
	requests []modelListRequest
	pages    map[string]modelListPage
	status   []int
}

func (server *modelListServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	server.mu.Lock()
	defer server.mu.Unlock()

	server.requests = append(
		server.requests,
		modelListRequest{
			path:          r.URL.Path,
			limit:         r.URL.Query().Get("limit"),
			afterID:       r.URL.Query().Get("after_id"),
			authorization: r.Header.Get("Authorization"),
			version:       r.Header.Get("Anthropic-Version"),
			beta:          r.Header.Get("Anthropic-Beta"),
		},
	)

	if len(server.status) > 0 {
		status := server.status[0]
		server.status = server.status[1:]
		if status != http.StatusOK {
			w.WriteHeader(status)

			return
		}
	}

	body, err := json.Marshal(server.pages[r.URL.Query().Get("after_id")])
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func supported() capabilitySupport { return capabilitySupport{Supported: true} }

func newTestModelLister(
	t *testing.T,
	handler *modelListServer,
	oauth *fakeOAuth,
) (*ModelLister, *Client) {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client := New(
		srv.Client(),
		oauth,
		Config{MessagesURL: srv.URL + "/v1/messages", OAuthAnthropicVersion: "2023-06-01"},
	)
	lister, err := NewModelLister(client, srv.Client(), "oauth-2025-04-20")
	if err != nil {
		t.Fatalf("NewModelLister: %v", err)
	}

	return lister, client
}

func TestModelListerFollowsPagesAndMapsCapabilities(t *testing.T) {
	t.Parallel()

	sonnet := modelInfo{
		ID:             "claude-sonnet-9",
		DisplayName:    "Claude Sonnet 9",
		Line:           "sonnet",
		Lifecycle:      "active",
		MaxInputTokens: 1_000_000,
		MaxTokens:      64_000,
	}
	sonnet.Capabilities.Effort = effortCapability{
		Supported: true,
		Low:       supported(),
		Medium:    supported(),
		High:      supported(),
		XHigh:     capabilitySupport{Supported: false},
		Max:       supported(),
	}
	sonnet.Capabilities.ImageInput = supported()
	sonnet.Capabilities.Thinking.Types.Adaptive = supported()

	haiku := modelInfo{
		ID:             "claude-haiku-9",
		DisplayName:    "Claude Haiku 9",
		Line:           "",
		Lifecycle:      "active",
		MaxInputTokens: 200_000,
		MaxTokens:      32_000,
	}
	retired := modelInfo{ID: "claude-retired-1", Lifecycle: "retired"}

	handler := &modelListServer{
		pages: map[string]modelListPage{
			"": {
				Data:    []modelInfo{sonnet},
				HasMore: true,
				LastID:  "claude-sonnet-9",
			},
			"claude-sonnet-9": {Data: []modelInfo{haiku, retired}, HasMore: false, LastID: ""},
		},
	}
	oauth := &fakeOAuth{initialToken: "live-token"}
	lister, client := newTestModelLister(t, handler, oauth)

	models, err := lister.ListModels(t.Context())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}

	want := []modeldiscovery.Model{
		{
			ID:               "claude-sonnet-9",
			DisplayName:      "Claude Sonnet 9",
			Line:             "sonnet",
			MaxInputTokens:   1_000_000,
			MaxOutputTokens:  64_000,
			Efforts:          []string{"low", "medium", "high", "max"},
			SupportsVision:   true,
			AdaptiveThinking: true,
		},
		{
			ID:              "claude-haiku-9",
			DisplayName:     "Claude Haiku 9",
			MaxInputTokens:  200_000,
			MaxOutputTokens: 32_000,
		},
	}
	if !reflect.DeepEqual(models, want) {
		t.Fatalf("models = %+v, want %+v", models, want)
	}

	if len(handler.requests) != 2 {
		t.Fatalf("requests = %+v, want 2", handler.requests)
	}

	for index, request := range handler.requests {
		if request.path != "/v1/models" || request.limit != "1000" ||
			request.authorization != "Bearer live-token" ||
			request.version != "2023-06-01" || request.beta != "oauth-2025-04-20" {
			t.Fatalf("request[%d] = %+v", index, request)
		}
	}

	if handler.requests[1].afterID != "claude-sonnet-9" {
		t.Fatalf("second after_id = %q, want claude-sonnet-9", handler.requests[1].afterID)
	}

	if lines := client.currentModelLines(); len(lines) != 1 ||
		lines["claude-sonnet-9"] != "sonnet" {
		t.Fatalf("model lines = %v, want only claude-sonnet-9=sonnet", lines)
	}
}

func TestModelListerRetriesOnceAfter401WithRefreshedToken(t *testing.T) {
	t.Parallel()

	handler := &modelListServer{
		pages:  map[string]modelListPage{"": {Data: nil, HasMore: false, LastID: ""}},
		status: []int{http.StatusUnauthorized, http.StatusOK},
	}
	oauth := &fakeOAuth{
		initialToken:   "stale-token",
		recoveredToken: "fresh-token",
		recoverCalls:   atomic.Int64{},
	}
	lister, _ := newTestModelLister(t, handler, oauth)

	if _, err := lister.ListModels(t.Context()); err != nil {
		t.Fatalf("ListModels: %v", err)
	}

	if len(handler.requests) != 2 || handler.requests[1].authorization != "Bearer fresh-token" {
		t.Fatalf("requests = %+v, want retry with fresh token", handler.requests)
	}

	if got := oauth.recoverCalls.Load(); got != 1 {
		t.Fatalf("recoverCalls = %d, want 1", got)
	}
}

func TestNewModelListerRejectsMessagesURLWithoutMessagesSegment(t *testing.T) {
	t.Parallel()

	client := New(nil, &fakeOAuth{}, Config{MessagesURL: "https://api.anthropic.com/v1/complete"})

	_, err := NewModelLister(client, http.DefaultClient, "oauth-2025-04-20")
	if err == nil {
		t.Fatal("NewModelLister accepted a messages_url without /messages")
	}
}
