package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/livetrack"
)

const (
	promptReadFrame         = `data: {"response":{"usageMetadata":{"promptTokenCount":100}}}` + "\n\n"
	cachedFrame             = `data: {"response":{"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":51}}}` + "\n\n"
	equalFrame              = `data: {"response":{"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":50}}}` + "\n\n"
	generationFinishedFrame = `data: {"response":{"candidates":[{"finishReason":"STOP"}]}}` + "\n\n"
)

func keepAliveResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

func newPingProvider(t *testing.T, generate streamTransport) *Provider {
	t.Helper()
	send := streamTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case listExperimentsPath:
			return keepAliveResponse(enabledExperiments), nil
		case availableModelsPath:
			return keepAliveResponse(`{"models":{"model":{}}}`), nil
		case streamGenerateContentPath:
			return generate(req)
		default:
			t.Errorf("unexpected endpoint %s", req.URL.Path)

			return nil, errors.New("unexpected endpoint")
		}
	})
	group := livetrack.NewGroup(livetrack.GroupOptions{})
	backend, err := NewProvider(
		provider.Deps{
			Config: config.AdapterConfig{
				Antigravity: config.AdapterAntigravity{
					Project:       "project",
					BaseURL:       "https://localhost",
					ClientVersion: "1.0.0",
				},
			},
			Auth:       staticBaselineTokenAuth("first"),
			HTTPClient: &http.Client{Transport: send},
		},
		WithKeepAlives(group),
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := backend.keepAlives.shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})

	return backend
}

func pingTurn(ctx context.Context, p *Provider, chat string) (provider.Result, error) {
	var req resolver.ResolvedRequest
	req.RequestID = "anonymous-request"
	req.Cursor.ConversationID = chat
	req.Model = "model"
	req.OpenAI.Messages = []openai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"original prompt"`)},
	}

	return p.Execute(ctx, req, nil)
}

func TestKeepAliveRequiresAnIdentifiedCompletedGeneration(t *testing.T) {
	const refusal = `data: {"response":{"promptFeedback":{"blockReason":"SAFETY"}}}` + "\n\n"
	const limit = `data: {"response":{"candidates":[{"finishReason":"MAX_TOKENS"}]}}` + "\n\n"
	const secondaryStop = `data: {"response":{"candidates":[{"index":1,"finishReason":"STOP"}]}}` + "\n\n"
	const explicitStop = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]}}]}}` + "\n\ndata: [DONE]\n\n"

	for _, scenario := range []struct {
		name       string
		chatSource string
		finish     string
		wantPings  int32
	}{
		{"named chat", clydeingress.ChatKeySourceNative, generationFinishedFrame, 1},
		{"new replay", clydeingress.ChatKeySourceAnonymousReplay, generationFinishedFrame, 0},
		{"stored replay", "reply", generationFinishedFrame, 1},
		{"explicit terminator after output", clydeingress.ChatKeySourceNative, explicitStop, 1},
		{"prompt refused", clydeingress.ChatKeySourceNative, refusal, 0},
		{
			"prompt refused before a stop frame",
			clydeingress.ChatKeySourceNative,
			refusal + generationFinishedFrame,
			0,
		},
		{"token limit", clydeingress.ChatKeySourceNative, limit, 0},
		{
			"secondary stop after token limit",
			clydeingress.ChatKeySourceNative,
			limit + secondaryStop,
			0,
		},
		{"incomplete", clydeingress.ChatKeySourceNative, "", 0},
	} {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				synctest.Test(
					t,
					func(t *testing.T) {
						var pings atomic.Int32
						backend := newPingProvider(
							t,
							func(req *http.Request) (*http.Response, error) {
								var envelope CodeAssistEnvelope
								if err := json.NewDecoder(req.Body).Decode(&envelope); err != nil {
									return nil, err
								}

								if envelope.Request.Labels != nil {
									pings.Add(1)

									return keepAliveResponse(equalFrame), nil
								}

								return keepAliveResponse(promptReadFrame + scenario.finish), nil
							},
						)
						var req resolver.ResolvedRequest
						req.RequestID = "request-1"
						req.Model = "model"
						req.Correlation = clydeingress.WithChatIdentity(
							req.Correlation,
							"chat",
							scenario.chatSource,
							"chat",
							"",
						)
						req.OpenAI.Messages = []openai.ChatMessage{
							{Role: "user", Content: json.RawMessage(`"original prompt"`)},
						}
						if _, err := backend.Execute(
							t.Context(),
							req,
							noopBaselineEventWriter{},
						); (err != nil) != (scenario.finish == "") {
							t.Fatalf("unexpected generation result: %v", err)
						}

						<-time.After(keepAliveInterval)
						synctest.Wait()
						if got := pings.Load(); got != scenario.wantPings {
							t.Fatalf("got %d pings, want %d", got, scenario.wantPings)
						}
					},
				)
			},
		)
	}
}

func TestKeepAliveUsageAndLimit(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		want        int
	}{
		{"majority cached", cachedFrame, 3},
		{"equal", equalFrame, 1},
		{"uncached", promptReadFrame, 1},
		{"missing usage", "data: {\"response\":{}}\n\n", 1},
		{"invalid response", "data: {\n\n", 1},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				synctest.Test(
					t,
					func(t *testing.T) {
						pings := make(chan CodeAssistEnvelope, 8)
						backend := newPingProvider(
							t,
							func(req *http.Request) (*http.Response, error) {
								var sent CodeAssistEnvelope
								if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
									return nil, err
								}

								if sent.Request.Labels == nil {
									return keepAliveResponse(
										promptReadFrame + cachedFrame + generationFinishedFrame,
									), nil
								}

								pings <- sent

								return keepAliveResponse(tc.frame), nil
							},
						)
						ctx, cancel := context.WithCancel(t.Context())
						result, err := pingTurn(ctx, backend, "chat")
						cancel()
						if err != nil || result.Usage.CachedTokens() != 51 {
							t.Fatalf("foreground usage: %+v, %v", result.Usage, err)
						}

						<-time.After(269 * time.Second)
						synctest.Wait()
						if len(pings) != 0 {
							t.Fatal("early keepalive")
						}

						<-time.After(time.Second)
						synctest.Wait()
						if len(
							pings,
						) != 1 || (<-pings).Request.Labels.RequestID != "chat-keepalive-1" {
							t.Fatal("missing or incorrect first ping")
						}

						<-time.After(4 * keepAliveInterval)
						synctest.Wait()
						if got := 1 + len(pings); got != tc.want {
							t.Fatalf("got %d pings, want %d", got, tc.want)
						}
					},
				)
			},
		)
	}
}

func TestKeepAliveReplacementAndIsolation(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			pings := make(chan string, 8)
			backend := newPingProvider(
				t,
				func(req *http.Request) (*http.Response, error) {
					var sent CodeAssistEnvelope
					if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
						return nil, err
					}

					if sent.Request.Labels != nil {
						pings <- sent.Request.SessionID

						return keepAliveResponse(promptReadFrame), nil
					}

					return keepAliveResponse(promptReadFrame + generationFinishedFrame), nil
				},
			)

			for _, chat := range []string{"one", "two", ""} {
				if _, err := pingTurn(t.Context(), backend, chat); err != nil {
					t.Fatal(err)
				}
			}

			<-time.After(time.Minute)
			if _, err := pingTurn(t.Context(), backend, "one"); err != nil {
				t.Fatal(err)
			}

			<-time.After(keepAliveInterval - time.Minute)
			synctest.Wait()
			if len(pings) != 1 || <-pings != "two" {
				t.Fatal("only the second chat should ping at the first deadline")
			}

			<-time.After(time.Minute)
			synctest.Wait()
			if len(pings) != 1 || <-pings != "one" {
				t.Fatal("only the replacement turn should ping at the second deadline")
			}
		},
	)
}

type rotatingLogin struct{ changed atomic.Bool }

func (login *rotatingLogin) Token(context.Context) (string, error) {
	if login.changed.Load() {
		return "next", nil
	}

	return "first", nil
}

func TestKeepAliveStopsBeforeSend(t *testing.T) {
	for _, reason := range []string{"account", "shutdown", "failed stream", "expired"} {
		t.Run(
			reason,
			func(t *testing.T) {
				synctest.Test(
					t,
					func(t *testing.T) {
						var calls atomic.Int32
						backend := newPingProvider(
							t,
							func(*http.Request) (*http.Response, error) {
								calls.Add(1)
								if reason == "failed stream" {
									return keepAliveResponse(promptReadFrame + "data: bad\n\n"), nil
								}

								return keepAliveResponse(
									promptReadFrame + generationFinishedFrame,
								), nil
							},
						)
						var login rotatingLogin
						backend.auth = &login
						now := backend.now
						var offset atomic.Int64
						backend.now = func() time.Time {
							return now().Add(time.Duration(offset.Load()))
						}
						_, err := pingTurn(t.Context(), backend, "chat")
						if (err != nil) != (reason == "failed stream") {
							t.Fatalf("generation error %v", err)
						}

						synctest.Wait()
						switch reason {
						case "account":
							login.changed.Store(true)
						case "shutdown":
							if err := backend.keepAlives.shutdown(t.Context()); err != nil {
								t.Fatal(err)
							}
						case "expired":
							offset.Store(int64(16 * time.Second))
						}

						<-time.After(keepAliveInterval + time.Minute)
						synctest.Wait()
						if calls.Load() != 1 {
							t.Fatalf(
								"got %d generations, want only the foreground request",
								calls.Load(),
							)
						}
					},
				)
			},
		)
	}
}

func TestKeepAliveRouteChange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		close bool
		want  int32
	}{
		{"stop on close", true, 1},
		{"keep open", false, 2},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				synctest.Test(
					t,
					func(t *testing.T) {
						var calls atomic.Int32
						backend := newPingProvider(
							t,
							func(*http.Request) (*http.Response, error) {
								calls.Add(1)

								return keepAliveResponse(
									promptReadFrame + generationFinishedFrame,
								), nil
							},
						)
						if tc.close {
							original := backend.client.httpClient.Transport
							backend.client.httpClient.Transport = streamTransport(
								func(r *http.Request) (*http.Response, error) {
									if r.URL.Path == availableModelsPath {
										return keepAliveResponse(
											`{"models":{"model":{"modelExperiments":{"experiments":{"claude-keepalive-stop-on-close":{"boolValue":true}}}}}}`,
										), nil
									}

									return original.RoundTrip(r)
								},
							)
						}

						registry := provider.NewRegistry[provider.Dispatch]()
						registry.Register(backend)
						if _, err := pingTurn(t.Context(), backend, "chat"); err != nil {
							t.Fatal(err)
						}

						registry.ReleaseOtherRoutes(t.Context(), resolver.ProviderCodex, "chat")
						<-time.After(keepAliveInterval)
						synctest.Wait()
						if calls.Load() != tc.want {
							t.Fatalf("got %d generations, want %d", calls.Load(), tc.want)
						}
					},
				)
			},
		)
	}
}

func TestKeepAliveStartsDuringStream(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			started := make(chan struct{})
			canceled := make(chan struct{})
			var calls atomic.Int32
			backend := newPingProvider(
				t,
				func(req *http.Request) (*http.Response, error) {
					if calls.Add(1) > 1 {
						close(started)
						<-req.Context().Done()
						close(canceled)

						return nil, req.Context().Err()
					}

					reader, writer := streamPipe(req.Context())
					go func() {
						<-time.After(time.Minute)
						_, _ = io.WriteString(writer, promptReadFrame)

						for range 2 {
							<-time.After(100 * time.Second)
							_, _ = io.WriteString(writer, cachedFrame)
						}
					}()

					return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
				},
			)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := pingTurn(ctx, backend, "chat")
				result <- err
			}()
			<-time.After(keepAliveInterval)
			synctest.Wait()
			if calls.Load() != 1 {
				t.Fatal("timer started before prompt usage")
			}

			<-time.After(time.Minute)
			synctest.Wait()
			select {
			case <-started:
			default:
				t.Fatal("later frames delayed the first ping")
			}

			cancel()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatalf("stream error: %v", err)
			}

			synctest.Wait()
			select {
			case <-canceled:
			default:
				t.Fatal("ping continued after the original stream failed")
			}
		},
	)
}

func TestKeepAliveUsesStartWhenUsageMissing(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			var calls atomic.Int32
			backend := newPingProvider(
				t,
				func(*http.Request) (*http.Response, error) {
					if calls.Add(1) == 1 {
						<-time.After(time.Minute)

						return keepAliveResponse(
							"data: {\"response\":{\"candidates\":[{\"finishReason\":\"STOP\"}]}}\n\n",
						), nil
					}

					return keepAliveResponse(promptReadFrame), nil
				},
			)
			if _, err := pingTurn(t.Context(), backend, "chat"); err != nil {
				t.Fatal(err)
			}

			<-time.After(keepAliveInterval - time.Minute)
			synctest.Wait()
			if calls.Load() != 2 {
				t.Fatal("expected a ping 270 seconds after the initial request")
			}
		},
	)
}
