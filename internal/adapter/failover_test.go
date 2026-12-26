package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

const failoverPoolPort = 11438

func newAntigravityFailoverServer(
	t *testing.T,
	surface config.AdapterIngressSurface,
	profiles []authprofile.ProfileID,
	now func() time.Time,
	tokenForProfile func(authprofile.ProfileID) (string, error),
	upstream http.Handler,
) (*Server, *authprofile.Dispatcher) {
	t.Helper()

	wire := newAntigravityTestUpstream(t, upstream)

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"antigravity": func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
				return authprofile.TokenSourceFunc(func(context.Context) (string, error) {
					return tokenForProfile(profile)
				}), nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			failoverPoolPort: {
				"antigravity": profiles,
			},
		},
		Now: now,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	cfg := baseConfig()
	cfg.Antigravity = config.AdapterAntigravity{
		Enabled:       true,
		BaseURL:       wire.URL,
		ClientVersion: "1.2.3",
		ClientID:      "fixture-client",
		ClientSecret:  "fixture-secret",
		Project:       "fixture-project",
	}
	cfg.Listeners = map[string]config.AdapterListenerConfig{
		"gemini_pool": {
			Port:    failoverPoolPort,
			Surface: surface,
			Logins:  map[string]string{"antigravity": "gemini_primary"},
		},
	}
	cfg.ModelRoutes = append(
		cfg.ModelRoutes,
		modelRouteForTest(
			"gemini-*",
			config.AdapterModelProviderAntigravity,
			config.AdapterIngressOpenAI,
			config.AdapterIngressCursor,
		),
	)

	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth: func(id adapterresolver.ProviderID) adapterprovider.AuthLookup {
				if id == adapterresolver.ProviderAntigravity {
					return dispatcher.ProviderAuth("antigravity")
				}

				return nil
			},
			AuthDispatcher: dispatcher,
			ReplyStore:     testReplyStore(t),
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New server: %v", err)
	}

	return srv, dispatcher
}

func servePoolRequest(
	t *testing.T,
	srv *Server,
	path string,
	surface config.AdapterIngressSurface,
	body string,
) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	ctx := context.WithValue(req.Context(), ingressLabelKey{}, string(surface))
	ctx = authprofile.WithIngressPort(ctx, failoverPoolPort)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)

	return rec
}

func TestAntigravityFailoverOn429SkipsCooledModelOnly(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seenTokens []string

	resetTimestamp := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	quotaBody := `{"error":{"code":429,"message":"Individual quota reached.","status":"RESOURCE_EXHAUSTED","details":[` +
		`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":"` +
		resetTimestamp + `"}}]}}`

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		rawBody, _ := io.ReadAll(r.Body)

		mu.Lock()
		seenTokens = append(seenTokens, token)
		mu.Unlock()

		if token == "tok-turnsandcolds" && strings.Contains(string(rawBody), "gemini-2.5-pro") {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, quotaBody)

			return
		}

		_, _ = io.WriteString(
			w,
			"data: "+
				`{"response":{"candidates":[{"content":{"parts":[{"text":"ok-from-`+token+`"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}`+"\n",
		)
	})

	srv, _ := newAntigravityFailoverServer(
		t,
		config.AdapterIngressOpenAI,
		[]authprofile.ProfileID{"turnsandcolds", "default"},
		time.Now,
		func(p authprofile.ProfileID) (string, error) { return "tok-" + p.String(), nil },
		upstream,
	)

	rec1 := servePoolRequest(
		t,
		srv,
		"/v1/chat/completions",
		config.AdapterIngressOpenAI,
		`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`,
	)
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "ok-from-tok-default") {
		t.Fatalf(
			"first pro request = (%d, %s), want 200 from tok-default",
			rec1.Code,
			rec1.Body.String(),
		)
	}

	// Second request for gemini-2.5-pro skips turnsandcolds directly.
	rec2 := servePoolRequest(
		t,
		srv,
		"/v1/chat/completions",
		config.AdapterIngressOpenAI,
		`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi again"}]}`,
	)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "ok-from-tok-default") {
		t.Fatalf(
			"second pro request = (%d, %s), want 200 from tok-default",
			rec2.Code,
			rec2.Body.String(),
		)
	}

	// Different model (gemini-2.5-flash) still uses primary turnsandcolds.
	rec3 := servePoolRequest(
		t,
		srv,
		"/v1/responses",
		config.AdapterIngressOpenAI,
		`{"model":"gemini-2.5-flash","input":"hi flash","stream":false}`,
	)
	if rec3.Code != http.StatusOK ||
		!strings.Contains(rec3.Body.String(), "ok-from-tok-turnsandcolds") {
		t.Fatalf(
			"flash request = (%d, %s), want 200 from tok-turnsandcolds",
			rec3.Code,
			rec3.Body.String(),
		)
	}

	mu.Lock()
	gotTokens := append([]string(nil), seenTokens...)
	mu.Unlock()

	wantTokens := []string{"tok-turnsandcolds", "tok-default", "tok-default", "tok-turnsandcolds"}
	if strings.Join(gotTokens, ",") != strings.Join(wantTokens, ",") {
		t.Fatalf("upstream token sequence = %v, want %v", gotTokens, wantTokens)
	}
}

func TestAntigravityFailoverOnAuthAndMissingCredentialSkipsAllModels(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seenTokens []string

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		seenTokens = append(seenTokens, token)
		mu.Unlock()

		if token == "tok-broken" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(
				w,
				`{"error":{"code":401,"message":"invalid token","status":"UNAUTHENTICATED"}}`,
			)

			return
		}

		_, _ = io.WriteString(
			w,
			"data: "+
				`{"response":{"candidates":[{"content":{"parts":[{"text":"ok-from-`+token+`"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}`+"\n",
		)
	})

	srv, _ := newAntigravityFailoverServer(
		t,
		config.AdapterIngressOpenAI,
		[]authprofile.ProfileID{"missing", "broken", "default"},
		time.Now,
		func(p authprofile.ProfileID) (string, error) {
			if p == "missing" {
				return "", os.ErrNotExist
			}

			return "tok-" + p.String(), nil
		},
		upstream,
	)

	rec1 := servePoolRequest(
		t,
		srv,
		"/v1/chat/completions",
		config.AdapterIngressOpenAI,
		`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`,
	)
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "ok-from-tok-default") {
		t.Fatalf(
			"first request = (%d, %s), want 200 from tok-default",
			rec1.Code,
			rec1.Body.String(),
		)
	}

	// Auth cooldown applies across all models, so flash skips both missing and broken.
	rec2 := servePoolRequest(
		t,
		srv,
		"/v1/chat/completions",
		config.AdapterIngressOpenAI,
		`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`,
	)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "ok-from-tok-default") {
		t.Fatalf(
			"second request = (%d, %s), want 200 from tok-default",
			rec2.Code,
			rec2.Body.String(),
		)
	}

	mu.Lock()
	gotTokens := append([]string(nil), seenTokens...)
	mu.Unlock()

	wantTokens := []string{"tok-broken", "tok-default", "tok-default"}
	if strings.Join(gotTokens, ",") != strings.Join(wantTokens, ",") {
		t.Fatalf("upstream token sequence = %v, want %v", gotTokens, wantTokens)
	}
}

func TestAntigravityFailoverDoesNotRetryOn400AndPreservesErrorBoundaryWhenExhausted(t *testing.T) {
	t.Parallel()

	var attempts int
	upstream400 := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(
			w,
			`{"error":{"code":400,"message":"bad prompt","status":"INVALID_ARGUMENT"}}`,
		)
	})

	srv400, _ := newAntigravityFailoverServer(
		t,
		config.AdapterIngressOpenAI,
		[]authprofile.ProfileID{"turnsandcolds", "default"},
		time.Now,
		func(p authprofile.ProfileID) (string, error) { return "tok-" + p.String(), nil },
		upstream400,
	)

	rec400 := servePoolRequest(
		t,
		srv400,
		"/v1/chat/completions",
		config.AdapterIngressOpenAI,
		`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`,
	)
	if rec400.Code != http.StatusBadRequest || attempts != 1 {
		t.Fatalf("400 response = (%d, attempts=%d), want 400 and 1 attempt", rec400.Code, attempts)
	}

	// Exhausted pool preserves OpenAI 429 and Cursor 400 error contracts.
	quotaErr := `{"error":{"code":429,"message":"Individual quota reached.","status":"RESOURCE_EXHAUSTED"}}`
	exhausted := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaErr)
	})

	srvOpenAI, _ := newAntigravityFailoverServer(
		t,
		config.AdapterIngressOpenAI,
		[]authprofile.ProfileID{"turnsandcolds", "default"},
		time.Now,
		func(p authprofile.ProfileID) (string, error) { return "tok-" + p.String(), nil },
		exhausted,
	)

	recOpenAI := servePoolRequest(
		t,
		srvOpenAI,
		"/v1/chat/completions",
		config.AdapterIngressOpenAI,
		`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`,
	)
	if recOpenAI.Code != http.StatusTooManyRequests {
		t.Fatalf("exhausted OpenAI status = %d, want 429", recOpenAI.Code)
	}

	srvCursor, _ := newAntigravityFailoverServer(
		t,
		config.AdapterIngressCursor,
		[]authprofile.ProfileID{"turnsandcolds", "default"},
		time.Now,
		func(p authprofile.ProfileID) (string, error) { return "tok-" + p.String(), nil },
		exhausted,
	)

	recCursor := servePoolRequest(
		t,
		srvCursor,
		"/v1/chat/completions",
		config.AdapterIngressCursor,
		`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`,
	)
	if recCursor.Code != http.StatusBadRequest {
		t.Fatalf("exhausted Cursor status = %d, want 400", recCursor.Code)
	}

	var parsed struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recCursor.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode Cursor error body: %v", err)
	}

	if parsed.Error.Type != "invalid_request_error" {
		t.Fatalf("Cursor error type = %q, want invalid_request_error", parsed.Error.Type)
	}
}

func TestExecuteWithProfileFailoverStopsAfterStreamCommitted(t *testing.T) {
	t.Parallel()

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			failoverPoolPort: {
				"antigravity": {"turnsandcolds", "default"},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	srv := &Server{
		deps: Deps{AuthDispatcher: dispatcher},
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	streamWriter := &providerStreamWriter{headersWritten: true}
	ctx := authprofile.WithIngressPort(t.Context(), failoverPoolPort)

	var calls int
	_, runErr := srv.executeWithProfileFailover(
		ctx,
		adapterresolver.ProviderAntigravity,
		"gemini-2.5-pro",
		"req-1",
		streamWriter,
		func(e error) *adapterError {
			return &adapterError{
				Class:      adapterErrorUpstreamRateLimited,
				HTTPStatus: http.StatusTooManyRequests,
				Cause:      e,
			}
		},
		func(context.Context) (adapterprovider.Result, error) {
			calls++

			return adapterprovider.Result{}, errors.New("mid-stream failure")
		},
	)
	if runErr == nil {
		t.Fatal("expected mid-stream error, got nil")
	}

	if calls != 1 {
		t.Fatalf("attempts after committed stream = %d, want 1", calls)
	}
}

func TestExecuteWithProfileFailoverDoesNotCooldownOnCanceledContext(t *testing.T) {
	t.Parallel()

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			failoverPoolPort: {
				"antigravity": {"turnsandcolds", "default"},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	srv := &Server{
		deps: Deps{AuthDispatcher: dispatcher},
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	canceledCtx, cancel := context.WithCancel(
		authprofile.WithIngressPort(t.Context(), failoverPoolPort),
	)
	cancel()

	var calls int
	_, runErr := srv.executeWithProfileFailover(
		canceledCtx,
		adapterresolver.ProviderAntigravity,
		"gemini-2.5-pro",
		"req-cancel",
		newProviderCollectorWriter(),
		func(e error) *adapterError {
			return &adapterError{Class: adapterErrorUpstreamAuthFailed, Cause: e}
		},
		func(context.Context) (adapterprovider.Result, error) {
			calls++

			return adapterprovider.Result{}, context.Canceled
		},
	)
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("canceled error = %v, want context.Canceled", runErr)
	}

	if calls != 1 {
		t.Fatalf("attempts on canceled context = %d, want 1", calls)
	}

	if _, _, cooled := dispatcher.Cooldowns().IsCooledDown(
		"antigravity",
		"turnsandcolds",
		"gemini-2.5-pro",
	); cooled {
		t.Fatal("canceled request must not cool down primary profile")
	}
}

type suspendedTestError struct {
	msg string
}

func (e suspendedTestError) Error() string          { return e.msg }
func (e suspendedTestError) AccountSuspended() bool { return true }

func TestFailoverQuarantinesSuspendedProfileAndFailsFastLocally(t *testing.T) {
	t.Parallel()

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			failoverPoolPort: {
				"antigravity": {"default"},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	srv := &Server{
		deps: Deps{AuthDispatcher: dispatcher},
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	ctx := authprofile.WithIngressPort(t.Context(), failoverPoolPort)
	var calls int

	_, firstErr := srv.executeWithProfileFailover(
		ctx,
		adapterresolver.ProviderAntigravity,
		"gemini-4-neon-high",
		"req-tos-1",
		newProviderCollectorWriter(),
		nil,
		func(context.Context) (adapterprovider.Result, error) {
			calls++

			return adapterprovider.Result{}, suspendedTestError{
				msg: "antigravity HTTP 403: violation of Terms of Service",
			}
		},
	)
	if firstErr == nil || calls != 1 {
		t.Fatalf("first call = (%v, calls=%d), want suspended error with 1 call", firstErr, calls)
	}

	_, secondErr := srv.executeWithProfileFailover(
		ctx,
		adapterresolver.ProviderAntigravity,
		"gemini-4-neon-high",
		"req-tos-2",
		newProviderCollectorWriter(),
		nil,
		func(context.Context) (adapterprovider.Result, error) {
			calls++

			return adapterprovider.Result{}, nil
		},
	)
	if secondErr == nil || calls != 1 {
		t.Fatalf(
			"second call = (%v, calls=%d), want local quarantine error with 1 upstream call",
			secondErr,
			calls,
		)
	}

	if !strings.Contains(secondErr.Error(), "Terms of Service") {
		t.Fatalf("second error = %q, want preserved suspension message", secondErr.Error())
	}
}
