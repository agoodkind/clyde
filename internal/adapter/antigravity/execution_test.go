package antigravity_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/cursor"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

type fixtureAuth struct{}

func (fixtureAuth) Token(context.Context) (string, error) {
	return "fixture-access-token", nil
}

func TestProviderExecutesResolvedGeminiRequest(t *testing.T) {
	server := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Header.Get("Authorization") != "Bearer fixture-access-token" {
				t.Error("request did not use the injected access token")
			}

			switch request.URL.Path {
			case "/v1internal:loadCodeAssist":
				_, _ = io.WriteString(
					writer,
					`{"currentTier":{"id":"fixture"},"cloudaicompanionProject":"fixture-project"}`,
				)
			case "/v1internal:streamGenerateContent":
				var envelope antigravity.CodeAssistEnvelope
				if err := json.NewDecoder(request.Body).Decode(&envelope); err != nil {
					t.Errorf("decode generation request: %v", err)
				}

				if envelope.Project != "fixture-project" || envelope.Model != "gemini-test" ||
					envelope.Request.SessionID != "conversation" ||
					!strings.HasPrefix(envelope.RequestID, "agent/conversation/1000/") {
					t.Errorf("unexpected generation request: %+v", envelope)
				}

				_, _ = io.WriteString(
					writer,
					"data: "+
						`{"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}]}}`+"\n",
				)
			default:
				t.Errorf("unexpected request path %s", request.URL.Path)
				writer.WriteHeader(http.StatusNotFound)
			}
		}),
	)
	defer server.Close()

	backend, err := antigravity.NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				BaseURL:       server.URL,
				ClientVersion: "1.0.0",
			},
		},
		Auth:       fixtureAuth{},
		HTTPClient: server.Client(),
		Now:        func() time.Time { return time.Unix(1, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}

	var events streamRecorder
	result, err := backend.Execute(
		t.Context(),
		resolver.ResolvedRequest{
			Model:  "gemini-test",
			Cursor: cursor.Request{ConversationID: "conversation"},
			OpenAI: openai.ChatRequest{
				Messages: []openai.ChatMessage{
					{Role: "user", Content: json.RawMessage(`"hello"`)},
				},
			},
		},
		&events,
	)
	if err != nil {
		t.Fatal(err)
	}

	if result.FinishReason != "stop" || len(events) != 1 {
		t.Fatalf("finish = %q, events = %#v", result.FinishReason, events)
	}

	event, ok := events[0].(render.TextDelta)
	if !ok || event.Text != "answer" {
		t.Fatalf("event = %#v, want answer text", events[0])
	}
}

func TestProviderDefaultsToPlaintextThoughts(t *testing.T) {
	var sawIncludeThoughts bool
	server := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/v1internal:loadCodeAssist":
				_, _ = io.WriteString(
					writer,
					`{"currentTier":{"id":"fixture"},"cloudaicompanionProject":"fixture-project"}`,
				)
			case "/v1internal:streamGenerateContent":
				var payload struct {
					Request struct {
						GenerationConfig struct {
							ThinkingConfig *struct {
								IncludeThoughts bool `json:"includeThoughts"`
							} `json:"thinkingConfig"`
						} `json:"generationConfig"`
					} `json:"request"`
				}
				if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
					t.Errorf("decode generation request: %v", err)
				}

				if payload.Request.GenerationConfig.ThinkingConfig != nil {
					sawIncludeThoughts = payload.Request.GenerationConfig.ThinkingConfig.IncludeThoughts
				}

				_, _ = io.WriteString(
					writer,
					"data: "+
						`{"response":{"candidates":[{"content":{"parts":[{"text":"plain thought","thought":true},{"text":"answer"}]},"finishReason":"STOP"}]}}`+"\n",
				)
			default:
				t.Errorf("unexpected request path %s", request.URL.Path)
				writer.WriteHeader(http.StatusNotFound)
			}
		}),
	)
	defer server.Close()

	backend, err := antigravity.NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				BaseURL:       server.URL,
				ClientVersion: "1.0.0",
			},
		},
		Auth:       fixtureAuth{},
		HTTPClient: server.Client(),
		Now:        func() time.Time { return time.Unix(1, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}

	var events streamRecorder
	if _, err := backend.Execute(
		t.Context(),
		resolver.ResolvedRequest{
			Model:  "gemini-test",
			Cursor: cursor.Request{ConversationID: "conversation"},
			OpenAI: openai.ChatRequest{
				Messages: []openai.ChatMessage{
					{Role: "user", Content: json.RawMessage(`"hello"`)},
				},
			},
		},
		&events,
	); err != nil {
		t.Fatal(err)
	}

	if !sawIncludeThoughts {
		t.Fatal("generationConfig.thinkingConfig.includeThoughts = false, want true by default")
	}

	if len(events) != 2 {
		t.Fatalf("events = %#v, want reasoning and text deltas", events)
	}

	reasoningEvent, ok := events[0].(render.ReasoningDelta)
	if !ok || reasoningEvent.Text != "plain thought" {
		t.Fatalf("events[0] = %#v, want ReasoningDelta with plain thought", events[0])
	}

	textEvent, ok := events[1].(render.TextDelta)
	if !ok || textEvent.Text != "answer" {
		t.Fatalf("events[1] = %#v, want TextDelta with answer", events[1])
	}
}

func TestProviderRetriesRetryableRateLimitAndSucceedsOnSecondAttempt(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/v1internal:streamGenerateContent" {
				t.Errorf("unexpected path %s", request.URL.Path)
				writer.WriteHeader(http.StatusNotFound)

				return
			}

			if attempts.Add(1) == 1 {
				writer.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(
					writer,
					`{"error":{"code":429,"message":"transient","details":[`+
						`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},`+
						`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"10ms"}]}}`,
				)

				return
			}

			_, _ = io.WriteString(
				writer,
				"data: "+
					`{"response":{"candidates":[{"content":{"parts":[{"text":"recovered"}]},"finishReason":"STOP"}]}}`+"\n",
			)
		}),
	)
	defer server.Close()

	backend, err := antigravity.NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				BaseURL:       server.URL,
				Project:       "fixture-project",
				ClientVersion: "1.0.0",
			},
		},
		Auth:       fixtureAuth{},
		HTTPClient: server.Client(),
		Now:        func() time.Time { return time.Unix(1, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}

	var events streamRecorder
	result, err := backend.Execute(
		t.Context(),
		resolver.ResolvedRequest{
			Model:  "gemini-test",
			Cursor: cursor.Request{ConversationID: "conversation"},
			OpenAI: openai.ChatRequest{
				Messages: []openai.ChatMessage{
					{Role: "user", Content: json.RawMessage(`"hello"`)},
				},
			},
		},
		&events,
	)
	if err != nil {
		t.Fatal(err)
	}

	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}

	if result.FinishReason != "stop" || len(events) != 1 {
		t.Fatalf("finish = %q, events = %#v", result.FinishReason, events)
	}

	event, ok := events[0].(render.TextDelta)
	if !ok || event.Text != "recovered" {
		t.Fatalf("event = %#v, want recovered", events[0])
	}
}

func TestProviderFailsFastWithoutRetryingLongOrTerminalRateLimits(t *testing.T) {
	tests := []struct {
		name       string
		retryAfter string
		body       string
		wantCode   string
	}{
		{
			name:       "retry after exceeds cap",
			retryAfter: "30",
			body: `{"error":{"code":429,"message":"wait long","details":[` +
				`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			wantCode: "RATE_LIMIT_EXCEEDED",
		},
		{
			name:       "quota exhausted",
			retryAfter: "1",
			body: `{"error":{"code":429,"message":"quota gone","details":[` +
				`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
			wantCode: "QUOTA_EXHAUSTED",
		},
	}

	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				var attempts atomic.Int32
				server := httptest.NewTLSServer(
					http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
						attempts.Add(1)
						writer.Header().Set("Retry-After", test.retryAfter)
						writer.WriteHeader(http.StatusTooManyRequests)
						_, _ = io.WriteString(writer, test.body)
					}),
				)
				defer server.Close()

				backend, err := antigravity.NewProvider(provider.Deps{
					Config: config.AdapterConfig{
						Antigravity: config.AdapterAntigravity{
							BaseURL:       server.URL,
							Project:       "fixture-project",
							ClientVersion: "1.0.0",
						},
					},
					Auth:       fixtureAuth{},
					HTTPClient: server.Client(),
					Now:        func() time.Time { return time.Unix(1, 0) },
				})
				if err != nil {
					t.Fatal(err)
				}

				var events streamRecorder
				started := time.Now()
				_, err = backend.Execute(
					t.Context(),
					resolver.ResolvedRequest{
						Model:  "gemini-test",
						Cursor: cursor.Request{ConversationID: "conversation"},
						OpenAI: openai.ChatRequest{
							Messages: []openai.ChatMessage{
								{Role: "user", Content: json.RawMessage(`"hello"`)},
							},
						},
					},
					&events,
				)
				elapsed := time.Since(started)
				var upstream *antigravity.UpstreamError
				if !errors.As(err, &upstream) || upstream.Code != test.wantCode {
					t.Fatalf("error = %v, want UpstreamError code %s", err, test.wantCode)
				}

				if got := attempts.Load(); got != 1 {
					t.Fatalf("attempts = %d, want 1", got)
				}

				if elapsed > 2*time.Second {
					t.Fatalf("elapsed = %v, expected immediate failure", elapsed)
				}
			},
		)
	}
}

func TestProviderCancelsDuringRetryBackoff(t *testing.T) {
	var attempts atomic.Int32
	firstAttemptSent := make(chan struct{})
	server := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			attempt := attempts.Add(1)
			writer.Header().Set("Retry-After", "10")
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(
				writer,
				`{"error":{"code":429,"message":"retry later","details":[`+
					`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			)
			if flusher, ok := writer.(http.Flusher); ok {
				flusher.Flush()
			}

			if attempt == 1 {
				close(firstAttemptSent)
			}
		}),
	)
	defer server.Close()

	backend, err := antigravity.NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				BaseURL:       server.URL,
				Project:       "fixture-project",
				ClientVersion: "1.0.0",
			},
		},
		Auth:       fixtureAuth{},
		HTTPClient: server.Client(),
		Now:        func() time.Time { return time.Unix(1, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		select {
		case <-firstAttemptSent:
			time.Sleep(25 * time.Millisecond)
			cancel()
		case <-ctx.Done():
		}
	}()

	var events streamRecorder
	started := time.Now()
	_, err = backend.Execute(
		ctx,
		resolver.ResolvedRequest{
			Model:  "gemini-test",
			Cursor: cursor.Request{ConversationID: "conversation"},
			OpenAI: openai.ChatRequest{
				Messages: []openai.ChatMessage{
					{Role: "user", Content: json.RawMessage(`"hello"`)},
				},
			},
		},
		&events,
	)
	elapsed := time.Since(started)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}

	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}

	if elapsed > 2*time.Second {
		t.Fatalf("elapsed = %v, expected prompt cancellation", elapsed)
	}
}
