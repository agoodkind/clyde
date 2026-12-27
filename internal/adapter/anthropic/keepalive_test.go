package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/livetrack"
)

type keepAliveRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn keepAliveRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func newKeepAliveTestClient(t *testing.T, fn keepAliveRoundTripFunc) *Client {
	t.Helper()
	oauth := &fakeOAuth{
		initialToken:   "test-token",
		recoveredToken: "test-token",
	}

	return &Client{
		http:         &http.Client{Transport: fn},
		oauth:        oauth,
		flavorLoader: newWireFlavorsLoader(),
		cfg: Config{
			MessagesURL:           "https://localhost/v1/messages",
			OAuthAnthropicVersion: "2023-06-01",
			BetaHeader:            "REDACTED-OAUTH-BETA",
			UserAgent:             "anthropic-test/0",
			CCVersion:             "1.0.0",
			CCEntrypoint:          "test",
			CaptureStore:          seedTestWireBaseline(t),
		},
	}
}

const keepAliveOKBody = `{"id":"msg_warm","type":"message","role":"assistant",` +
	`"content":[],"usage":{"input_tokens":1,"output_tokens":1}}`

func keepAliveOKResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(keepAliveOKBody)),
	}
}

func sampleKeepAliveRequest() Request {
	return Request{
		Model: "claude-sonnet-4-6",
		SystemBlocks: []SystemBlock{
			{
				Type:         "text",
				Text:         "system prompt",
				CacheControl: &CacheControl{Type: "ephemeral"},
			},
		},
		Messages: []Message{
			{
				Role: "user",
				Content: []ContentBlock{
					{Type: "text", Text: "hello"},
				},
			},
			{
				Role: "assistant",
				Content: []ContentBlock{
					{Type: "text", Text: "hi there"},
				},
			},
		},
		MaxTokens:    4096,
		Stream:       true,
		Thinking:     &Thinking{Type: "enabled", BudgetTokens: 2048},
		OutputConfig: &OutputConfig{Effort: "high"},
		ContextManagement: &ContextManagement{
			Edits: []ContextManagementEdit{{Type: "clear_thinking_20251015"}},
		},
		Tools: []Tool{
			{
				Name:        "read_file",
				Description: "read a file",
				InputSchema: json.RawMessage(`{"type":"object"}`),
			},
		},
		ToolChoice: &ToolChoice{Type: "auto"},
		RequestHeaders: &RequestMetadataHeaders{
			ClientRequestID: "req-1",
			PromptID:        "prompt-1",
		},
		OnHeaders: func(http.Header) {},
	}
}

func TestBuildCacheWarmRequestStripsToolsAndSetsMaxTokensOne(t *testing.T) {
	t.Parallel()

	orig := sampleKeepAliveRequest()
	warm := BuildCacheWarmRequest(orig)

	if warm.Stream {
		t.Fatalf("warm.Stream = true, want false")
	}

	if warm.MaxTokens != 1 {
		t.Fatalf("warm.MaxTokens = %d, want 1", warm.MaxTokens)
	}

	if warm.Thinking != nil {
		t.Fatalf("warm.Thinking = %+v, want nil", warm.Thinking)
	}

	if warm.OutputConfig != nil {
		t.Fatalf("warm.OutputConfig = %+v, want nil", warm.OutputConfig)
	}

	if warm.ContextManagement != nil {
		t.Fatalf("warm.ContextManagement = %+v, want nil", warm.ContextManagement)
	}

	if warm.Tools != nil {
		t.Fatalf("warm.Tools = %v, want nil", warm.Tools)
	}

	if warm.ToolChoice != nil {
		t.Fatalf("warm.ToolChoice = %v, want nil", warm.ToolChoice)
	}

	if warm.RequestHeaders != nil {
		t.Fatalf("warm.RequestHeaders = %+v, want nil", warm.RequestHeaders)
	}

	if warm.OnHeaders != nil {
		t.Fatalf("warm.OnHeaders != nil, want nil")
	}

	if len(warm.SystemBlocks) != len(orig.SystemBlocks) ||
		warm.SystemBlocks[0].Text != orig.SystemBlocks[0].Text {
		t.Fatalf("warm.SystemBlocks = %+v, want %+v", warm.SystemBlocks, orig.SystemBlocks)
	}

	if len(warm.Messages) != len(orig.Messages)+1 {
		t.Fatalf("len(warm.Messages) = %d, want %d", len(warm.Messages), len(orig.Messages)+1)
	}

	if warm.Messages[0].Content[0].Text != "hello" ||
		warm.Messages[1].Content[0].Text != "hi there" {
		t.Fatalf("prior messages altered: %+v", warm.Messages[:2])
	}

	lastMsg := warm.Messages[len(warm.Messages)-1]
	if lastMsg.Role != "user" {
		t.Fatalf("lastMsg.Role = %q, want user", lastMsg.Role)
	}

	if len(lastMsg.Content) != 1 || lastMsg.Content[0].Type != "text" ||
		lastMsg.Content[0].Text != cacheWarmUserContent {
		t.Fatalf(
			"lastMsg.Content = %+v, want single text block %q",
			lastMsg.Content,
			cacheWarmUserContent,
		)
	}

	// Ensure original request slices were not mutated.
	if len(orig.Messages) != 2 {
		t.Fatalf("orig.Messages mutated to length %d", len(orig.Messages))
	}

	if len(orig.Tools) != 1 || orig.ToolChoice == nil || orig.OnHeaders == nil ||
		orig.OutputConfig == nil || orig.RequestHeaders == nil {
		t.Fatalf("orig request fields mutated")
	}
}

func TestWarmCacheDoesNotReuseRequestMetadata(t *testing.T) {
	t.Parallel()

	original := RequestMetadataHeaders{
		ClientRequestID: "original-request",
		PromptID:        "original-prompt",
		AgentID:         "original-agent",
		Compaction:      "original-compaction",
	}
	req := sampleKeepAliveRequest()
	headers := original
	req.RequestHeaders = &headers

	var sent *RequestMetadataHeaders
	client := newKeepAliveTestClient(
		t,
		func(ping *http.Request) (*http.Response, error) {
			sent = ExtractRequestMetadataHeaders(ping.Header)

			return keepAliveOKResponse(), nil
		},
	)
	provider := NewProvider(adapterprovider.Deps{}, ProviderOptions{Client: client})
	seen := map[string]bool{original.ClientRequestID: true}

	for range 2 {
		if err := provider.WarmCache(t.Context(), req); err != nil {
			t.Fatal(err)
		}

		if sent == nil || sent.ClientRequestID == "" || seen[sent.ClientRequestID] {
			t.Fatal("cache ping did not receive a fresh request ID")
		}

		seen[sent.ClientRequestID] = true
		if *sent != (RequestMetadataHeaders{ClientRequestID: sent.ClientRequestID}) {
			t.Fatal("cache ping reused metadata from the original request")
		}
	}

	if *req.RequestHeaders != original {
		t.Fatal("cache warming changed the original request metadata")
	}
}

func TestKeepAliveDisabledSendsZeroPings(t *testing.T) {
	t.Parallel()

	var sent atomic.Int32
	client := newKeepAliveTestClient(
		t,
		func(_ *http.Request) (*http.Response, error) {
			sent.Add(1)

			return keepAliveOKResponse(), nil
		},
	)
	group := livetrack.NewGroup(livetrack.GroupOptions{})
	provider := NewProvider(
		adapterprovider.Deps{},
		ProviderOptions{
			Client:         client,
			KeepAliveGroup: group,
			KeepAliveConfig: config.AnthropicPromptCacheKeepAliveConfig{
				Enabled:  false,
				Interval: config.Duration(5 * time.Millisecond),
				MaxPings: 3,
			},
		},
	)

	profile := authprofile.DefaultProfile
	req := sampleKeepAliveRequest()
	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: profile,
			Chat:    "chat-disabled",
			LastReq: req,
		},
	)

	provider.keepAlives.mu.Lock()
	activeCount := len(provider.keepAlives.active)
	provider.keepAlives.mu.Unlock()
	if activeCount != 0 {
		t.Fatalf("active keepalive count = %d, want 0", activeCount)
	}

	time.Sleep(25 * time.Millisecond)
	if got := sent.Load(); got != 0 {
		t.Fatalf("sent pings = %d, want 0", got)
	}

	group.Quiesce(t.Context(), "test", livetrack.Budget{Cap: time.Second})
}

func TestKeepAliveSendsWarmPingsAndRespectsMaxPings(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		captured []Request
	)
	pingCh := make(chan struct{}, 4)

	client := newKeepAliveTestClient(
		t,
		func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}

			var decoded Request
			if err := json.Unmarshal(body, &decoded); err != nil {
				return nil, err
			}

			mu.Lock()
			captured = append(captured, decoded)
			mu.Unlock()
			pingCh <- struct{}{}

			return keepAliveOKResponse(), nil
		},
	)

	group := livetrack.NewGroup(livetrack.GroupOptions{})
	provider := NewProvider(
		adapterprovider.Deps{},
		ProviderOptions{
			Client:         client,
			KeepAliveGroup: group,
			KeepAliveConfig: config.AnthropicPromptCacheKeepAliveConfig{
				Enabled:  true,
				Interval: config.Duration(15 * time.Millisecond),
				MaxPings: 2,
			},
		},
	)
	t.Cleanup(func() {
		group.Quiesce(context.Background(), "test-cleanup", livetrack.Budget{Cap: time.Second})
	})

	profile := authprofile.DefaultProfile
	req := sampleKeepAliveRequest()
	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: profile,
			Chat:    "chat-pings",
			LastReq: req,
		},
	)

	deadline := time.After(2 * time.Second)

	for i := range 2 {
		select {
		case <-pingCh:
		case <-deadline:
			t.Fatalf("timed out waiting for keepalive ping %d", i+1)
		}
	}

	// Wait past additional intervals to ensure no third ping is sent.
	select {
	case <-pingCh:
		t.Fatalf("received unexpected 3rd keepalive ping")
	case <-time.After(60 * time.Millisecond):
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("captured %d pings, want 2", len(captured))
	}

	for i, req := range captured {
		if req.MaxTokens != 1 || req.Stream {
			t.Fatalf(
				"ping %d: MaxTokens=%d Stream=%v, want MaxTokens=1 Stream=false",
				i+1,
				req.MaxTokens,
				req.Stream,
			)
		}

		lastMsg := req.Messages[len(req.Messages)-1]
		if lastMsg.Role != "user" || len(lastMsg.Content) != 1 ||
			lastMsg.Content[0].Text != cacheWarmUserContent {
			t.Fatalf("ping %d: trailing message = %+v, want %q", i+1, lastMsg, cacheWarmUserContent)
		}
	}
}

func TestKeepAliveReplacementAndLeaveChatCancelsTimer(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		captured []Request
	)
	pingCh := make(chan Request, 4)

	client := newKeepAliveTestClient(
		t,
		func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}

			var decoded Request
			if err := json.Unmarshal(body, &decoded); err != nil {
				return nil, err
			}

			mu.Lock()
			captured = append(captured, decoded)
			mu.Unlock()
			pingCh <- decoded

			return keepAliveOKResponse(), nil
		},
	)

	group := livetrack.NewGroup(livetrack.GroupOptions{})
	provider := NewProvider(
		adapterprovider.Deps{},
		ProviderOptions{
			Client:         client,
			KeepAliveGroup: group,
			KeepAliveConfig: config.AnthropicPromptCacheKeepAliveConfig{
				Enabled:     true,
				Interval:    config.Duration(40 * time.Millisecond),
				MaxPings:    2,
				StopOnClose: true,
			},
		},
	)
	t.Cleanup(func() {
		group.Quiesce(context.Background(), "test-cleanup", livetrack.Budget{Cap: time.Second})
	})

	firstReq := sampleKeepAliveRequest()
	firstReq.Messages[0].Content[0].Text = "first-turn"
	secondReq := sampleKeepAliveRequest()
	secondReq.Messages[0].Content[0].Text = "second-turn"

	profile := authprofile.DefaultProfile
	// Schedule first turn, then immediately replace it with second turn.
	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: profile,
			Chat:    "chat-replace",
			LastReq: firstReq,
		},
	)
	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: profile,
			Chat:    "chat-replace",
			LastReq: secondReq,
		},
	)

	select {
	case got := <-pingCh:
		if got.Messages[0].Content[0].Text != "second-turn" {
			t.Fatalf(
				"first ping carried %q, want second-turn (old timer should be replaced)",
				got.Messages[0].Content[0].Text,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for replacement keepalive ping")
	}

	// Now schedule a turn on another chat and cancel it via LeaveChat before it fires.
	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: profile,
			Chat:    "chat-leave",
			LastReq: firstReq,
		},
	)
	provider.LeaveChat(t.Context(), "chat-leave")

	provider.keepAlives.mu.Lock()
	_, stillActive := provider.keepAlives.active[keepAliveKey{
		profile: authprofile.DefaultProfile,
		chat:    "chat-leave",
		login:   "",
	}]
	provider.keepAlives.mu.Unlock()
	if stillActive {
		t.Fatal("chat-leave still active after LeaveChat with StopOnClose=true")
	}

	// Cancel chat-replace as well and confirm no further pings arrive.
	provider.LeaveChat(t.Context(), "chat-replace")
	time.Sleep(90 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("captured %d pings after LeaveChat, want 1", len(captured))
	}
}

func TestKeepAliveQuiesceStopsBackgroundGoroutines(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)

	client := newKeepAliveTestClient(
		t,
		func(req *http.Request) (*http.Response, error) {
			select {
			case started <- struct{}{}:
			default:
			}

			<-req.Context().Done()

			select {
			case canceled <- struct{}{}:
			default:
			}

			return nil, req.Context().Err()
		},
	)

	group := livetrack.NewGroup(livetrack.GroupOptions{})
	provider := NewProvider(
		adapterprovider.Deps{},
		ProviderOptions{
			Client:         client,
			KeepAliveGroup: group,
			KeepAliveConfig: config.AnthropicPromptCacheKeepAliveConfig{
				Enabled:  true,
				Interval: config.Duration(5 * time.Millisecond),
				MaxPings: 3,
			},
		},
	)

	profile := authprofile.DefaultProfile
	req := sampleKeepAliveRequest()
	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: profile,
			Chat:    "chat-quiesce-inflight",
			LastReq: req,
		},
	)
	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: profile,
			Chat:    "chat-quiesce-waiting",
			LastReq: req,
			TTL:     "1h",
		},
	)

	// Wait until the short-interval ping is in-flight so Quiesce tests both
	// an active HTTP ping and a sleeping timer.
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight keepalive ping to start")
	}

	group.Quiesce(t.Context(), "test-quiesce", livetrack.Budget{Cap: 2 * time.Second})

	select {
	case <-canceled:
	default:
		t.Fatal("Quiesce returned before in-flight keepalive request context was canceled")
	}

	provider.keepAlives.mu.Lock()
	activeAfter := provider.keepAlives.active
	provider.keepAlives.mu.Unlock()
	if activeAfter != nil {
		t.Fatalf("keepAlives.active = %v, want nil after Quiesce", activeAfter)
	}
}

func TestKeepAliveDistinctProfileChatLoginKeysDoNotCollide(t *testing.T) {
	t.Parallel()

	pingCh := make(chan string, 6)
	client := newKeepAliveTestClient(
		t,
		func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}

			var decoded Request
			if err := json.Unmarshal(body, &decoded); err != nil {
				return nil, err
			}

			pingCh <- decoded.Messages[0].Content[0].Text

			return keepAliveOKResponse(), nil
		},
	)

	group := livetrack.NewGroup(livetrack.GroupOptions{})
	provider := NewProvider(
		adapterprovider.Deps{},
		ProviderOptions{
			Client:         client,
			KeepAliveGroup: group,
			KeepAliveConfig: config.AnthropicPromptCacheKeepAliveConfig{
				Enabled:  true,
				Interval: config.Duration(25 * time.Millisecond),
				MaxPings: 1,
			},
		},
	)
	t.Cleanup(func() {
		group.Quiesce(context.Background(), "test-cleanup", livetrack.Budget{Cap: time.Second})
	})

	reqA := sampleKeepAliveRequest()
	reqA.Messages[0].Content[0].Text = "work-acct-a"
	reqB := sampleKeepAliveRequest()
	reqB.Messages[0].Content[0].Text = "work-acct-b"
	reqC := sampleKeepAliveRequest()
	reqC.Messages[0].Content[0].Text = "personal-acct-a"

	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: authprofile.ProfileID("work"),
			Chat:    "shared-chat",
			Login:   "acct-a",
			LastReq: reqA,
		},
	)
	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: authprofile.ProfileID("work"),
			Chat:    "shared-chat",
			Login:   "acct-b",
			LastReq: reqB,
		},
	)
	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: authprofile.ProfileID("personal"),
			Chat:    "shared-chat",
			Login:   "acct-a",
			LastReq: reqC,
		},
	)

	provider.keepAlives.mu.Lock()
	activeCount := len(provider.keepAlives.active)
	provider.keepAlives.mu.Unlock()
	if activeCount != 3 {
		t.Fatalf(
			"active keepalive count = %d, want 3 distinct (profile, chat, login) keys",
			activeCount,
		)
	}

	seen := make(map[string]bool, 3)
	deadline := time.After(2 * time.Second)

	for range 3 {
		select {
		case tag := <-pingCh:
			seen[tag] = true
		case <-deadline:
			t.Fatalf("timed out waiting for pings; received %v", seen)
		}
	}

	for _, want := range []string{"work-acct-a", "work-acct-b", "personal-acct-a"} {
		if !seen[want] {
			t.Fatalf("missing warm ping for %q; got %v", want, seen)
		}
	}
}

type switchableAccountOAuth struct {
	mu        sync.Mutex
	token     string
	accountID string
}

func (s *switchableAccountOAuth) Token(_ context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.token, nil
}

func (s *switchableAccountOAuth) ForceRefresh(ctx context.Context) (string, error) {
	return s.Token(ctx)
}

func (s *switchableAccountOAuth) AccountID(_ context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.accountID, nil
}

func (s *switchableAccountOAuth) setAccountID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accountID = id
}

func TestKeepAliveLeaveChatScopesCancellationToListenerProfile(t *testing.T) {
	t.Parallel()

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			authprofile.ProviderKey("anthropic"): func(
				profile authprofile.ProfileID,
			) (authprofile.TokenSource, error) {
				return authprofile.TokenSourceFunc(func(_ context.Context) (string, error) {
					return "token-" + profile.String(), nil
				}), nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			11435: {authprofile.ProviderKey("anthropic"): {"work"}},
			11436: {authprofile.ProviderKey("anthropic"): {"personal"}},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	client := newKeepAliveTestClient(
		t,
		func(_ *http.Request) (*http.Response, error) {
			return keepAliveOKResponse(), nil
		},
	)
	client.oauth = dispatcher.ProviderAuth(authprofile.ProviderKey("anthropic"))

	group := livetrack.NewGroup(livetrack.GroupOptions{})
	provider := NewProvider(
		adapterprovider.Deps{},
		ProviderOptions{
			Client:         client,
			KeepAliveGroup: group,
			KeepAliveConfig: config.AnthropicPromptCacheKeepAliveConfig{
				Enabled:     true,
				Interval:    config.Duration(time.Hour),
				MaxPings:    2,
				StopOnClose: true,
			},
		},
	)
	t.Cleanup(func() {
		group.Quiesce(context.Background(), "test-cleanup", livetrack.Budget{Cap: time.Second})
	})

	req := sampleKeepAliveRequest()
	provider.ScheduleKeepAlive(
		authprofile.WithIngressPort(t.Context(), 11435),
		KeepAliveEntry{
			Profile: authprofile.ProfileID("work"),
			Chat:    "shared-chat",
			LastReq: req,
		},
	)
	provider.ScheduleKeepAlive(
		authprofile.WithIngressPort(t.Context(), 11436),
		KeepAliveEntry{
			Profile: authprofile.ProfileID("personal"),
			Chat:    "shared-chat",
			LastReq: req,
		},
	)

	// Leaving the chat on port 11435 (profile "work") must only cancel "work".
	provider.LeaveChat(authprofile.WithIngressPort(t.Context(), 11435), "shared-chat")

	provider.keepAlives.mu.Lock()
	_, workActive := provider.keepAlives.active[keepAliveKey{
		profile: authprofile.ProfileID("work"),
		chat:    "shared-chat",
		login:   "",
	}]
	_, personalActive := provider.keepAlives.active[keepAliveKey{
		profile: authprofile.ProfileID("personal"),
		chat:    "shared-chat",
		login:   "",
	}]
	provider.keepAlives.mu.Unlock()

	if workActive {
		t.Fatal("work keepalive still active after LeaveChat on port 11435")
	}

	if !personalActive {
		t.Fatal("personal keepalive was canceled by LeaveChat on port 11435")
	}
}

func TestKeepAliveWarmCacheSkipsWhenAccountChanged(t *testing.T) {
	t.Parallel()

	var sent atomic.Int32
	oauth := &switchableAccountOAuth{
		token:     "test-token",
		accountID: "acct-original",
	}
	client := newKeepAliveTestClient(
		t,
		func(_ *http.Request) (*http.Response, error) {
			sent.Add(1)

			return keepAliveOKResponse(), nil
		},
	)
	client.oauth = oauth

	group := livetrack.NewGroup(livetrack.GroupOptions{})
	provider := NewProvider(
		adapterprovider.Deps{},
		ProviderOptions{
			Client:         client,
			KeepAliveGroup: group,
			KeepAliveConfig: config.AnthropicPromptCacheKeepAliveConfig{
				Enabled:  true,
				Interval: config.Duration(25 * time.Millisecond),
				MaxPings: 2,
			},
		},
	)
	t.Cleanup(func() {
		group.Quiesce(context.Background(), "test-cleanup", livetrack.Budget{Cap: time.Second})
	})

	provider.ScheduleKeepAlive(
		t.Context(),
		KeepAliveEntry{
			Profile: authprofile.DefaultProfile,
			Chat:    "chat-account-switch",
			LastReq: sampleKeepAliveRequest(),
		},
	)

	// Switch the active account before the first keepalive timer fires.
	oauth.setAccountID("acct-switched")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		provider.keepAlives.mu.Lock()
		activeCount := len(provider.keepAlives.active)
		provider.keepAlives.mu.Unlock()
		if activeCount == 0 {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	provider.keepAlives.mu.Lock()
	remaining := len(provider.keepAlives.active)
	provider.keepAlives.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("active keepalive count = %d, want 0 after account change", remaining)
	}

	if got := sent.Load(); got != 0 {
		t.Fatalf("sent warm pings = %d, want 0 after account change", got)
	}
}
