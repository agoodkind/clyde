package antigravity

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
)

type interruptedGenerationReader struct{}

func (interruptedGenerationReader) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func TestAntigravityRetriesTransportFromCheckpoint(t *testing.T) {
	synctest.Test(t, testTransportContinuation)
}

func testTransportContinuation(t *testing.T) {
	const checkpoint = `data: {"response":{"candidates":[{"continuationToken":"YWJj","content":{"parts":[{"text":"alpha"},{"functionCall":{"id":"call-a","name":"lookup","willContinue":true}},{"functionCall":{"partialArgs":[{"stringValue":"{\"x\":"}]}}]}}],"usageMetadata":{"promptTokenCount":9,"cachedContentTokenCount":4,"candidatesTokenCount":2,"thoughtsTokenCount":1}}}` + "\n\n"
	const unchecked = `data: {"response":{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[{"stringValue":"999"}]}}]}}],"usageMetadata":{"candidatesTokenCount":40,"thoughtsTokenCount":20}}}` + "\n\n"
	const suffix = `data: {"response":{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[{"stringValue":"42}"}]}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":99,"cachedContentTokenCount":98,"candidatesTokenCount":1,"thoughtsTokenCount":1}}}` + "\n\n"
	const unavailable = `{"error":{"status":"UNAVAILABLE","code":503}}`

	var requests []CodeAssistEnvelope
	transport := streamTransport(func(request *http.Request) (*http.Response, error) {
		var envelope CodeAssistEnvelope
		if err := json.NewDecoder(request.Body).Decode(&envelope); err != nil {
			return nil, err
		}

		requests = append(requests, envelope)
		if len(requests) == 1 {
			body := io.MultiReader(
				strings.NewReader(checkpoint+unchecked),
				interruptedGenerationReader{},
			)

			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
		}

		if len(requests) == 2 {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Body:       io.NopCloser(strings.NewReader(unavailable)),
			}, nil
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(suffix)),
		}, nil
	})
	backend := continuationTestBackend(t, transport)
	var events generationEvents
	result, err := runContinuationTest(t, backend, &events)
	if err != nil || len(
		requests,
	) != 3 || len(events) != 2 || result.FinishReason != "tool_calls" ||
		result.Usage.PromptTokens != 9 || result.Usage.CachedTokens() != 4 ||
		result.Usage.CompletionTokens != 5 ||
		result.Usage.TotalTokens != 14 {
		t.Fatalf("requests=%d events=%v result=%+v err=%v", len(requests), events, result, err)
	}

	if requests[1].Request.ContinuationToken != "YWJj" ||
		requests[2].Request.ContinuationToken != "YWJj" {
		t.Fatal("the resumed attempts did not send the same checkpoint")
	}

	alpha, ok := events[0].(render.TextDelta)
	if !ok || alpha.Text != "alpha" {
		t.Fatalf("unexpected text event: %+v", events[0])
	}

	delta, ok := events[1].(render.ToolCallDelta)
	if !ok || len(delta.ToolCalls) != 1 || delta.ToolCalls[0].ID != "call-a" ||
		delta.ToolCalls[0].Function.Arguments != `{"x":42}` {
		t.Fatalf("unexpected completed tool call: %+v", events[1])
	}
}

func TestAntigravityDoesNotResumeThrottledGeneration(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			const checkpoint = `data: {"response":{"candidates":[{"continuationToken":"YWJj","content":{"parts":[{"text":"alpha"}]}}]}}` + "\n\n"
			const exhausted = `data: {"error":{"status":"RESOURCE_EXHAUSTED","code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}` + "\n\n"

			calls := 0
			transport := streamTransport(func(*http.Request) (*http.Response, error) {
				calls++
				body := io.NopCloser(strings.NewReader(checkpoint + exhausted))

				return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
			})
			backend := continuationTestBackend(t, transport)
			var events generationEvents
			_, err := runContinuationTest(t, backend, &events)
			upstream, ok := errors.AsType[*UpstreamError](err)
			if calls != 1 || len(events) != 1 || !ok ||
				upstream.Status != http.StatusTooManyRequests {
				t.Fatalf("calls=%d events=%d downstream error=%v", calls, len(events), err)
			}
		},
	)
}

func TestKeepAliveUsesFinalContinuationOutcome(t *testing.T) {
	for _, outcome := range []struct {
		finish string
		pings  int
	}{
		{"STOP", 1},
		{"MAX_TOKENS", 0},
		{"SAFETY", 0},
	} {
		t.Run(
			outcome.finish,
			func(t *testing.T) {
				synctest.Test(
					t,
					func(t *testing.T) {
						generations, pings := 0, 0
						backend := newPingProvider(
							t,
							func(req *http.Request) (*http.Response, error) {
								var envelope CodeAssistEnvelope
								if err := json.NewDecoder(req.Body).Decode(&envelope); err != nil {
									return nil, err
								}

								if envelope.Request.Labels != nil {
									pings++

									return keepAliveResponse(equalFrame), nil
								}

								generations++
								if envelope.Request.ContinuationToken == "" {
									const checkpoint = `data: {"response":{"candidates":[{"continuationToken":"YWJj","finishReason":"MAX_TOKENS"}]}}` + "\n\n"

									return keepAliveResponse(promptReadFrame + checkpoint), nil
								}

								final := `data: {"response":{"candidates":[{"finishReason":"` + outcome.finish + `"}]}}` + "\n\n"

								return keepAliveResponse(final), nil
							},
						)
						if _, err := pingTurn(t.Context(), backend, "chat"); err != nil {
							t.Fatal(err)
						}

						<-time.After(keepAliveInterval)
						synctest.Wait()
						if generations != 2 || pings != outcome.pings {
							t.Fatalf(
								"got %d generations and %d pings, want 2 and %d",
								generations,
								pings,
								outcome.pings,
							)
						}
					},
				)
			},
		)
	}
}

func continuationTestBackend(t *testing.T, transport http.RoundTripper) *Provider {
	t.Helper()

	client, err := NewClient(ClientOptions{
		BaseURL:    "https://localhost",
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}

	return &Provider{client: client, now: time.Now}
}

func runContinuationTest(
	t *testing.T,
	backend *Provider,
	events *generationEvents,
) (provider.Result, error) {
	t.Helper()

	var envelope CodeAssistEnvelope
	envelope.Request.Contents = []content{{Parts: []part{textPart("original")}}}
	initial, err := backend.prepareGeneration(
		t.Context(),
		"fixture-token",
		envelope,
		nil,
		EnvelopeMetadata{},
	)
	if err != nil {
		t.Fatal(err)
	}

	return backend.executeStream(t.Context(), initial, events, nil)
}
