package antigravity

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"goodkind.io/clyde/internal/adapter/render"
)

func TestRetryReusesEncodedGeneration(t *testing.T) {
	synctest.Test(t, testGenerationRetry)
}

func TestGenericRateLimitBackoff(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			var attempts []time.Time
			send := streamTransport(func(*http.Request) (*http.Response, error) {
				attempts = append(attempts, time.Now())

				return genericRateLimitResponse(), nil
			})
			backend := continuationTestBackend(t, send)
			var events generationEvents
			_, err := runContinuationTest(t, backend, &events)
			upstream, ok := errors.AsType[*UpstreamError](err)
			if !ok || upstream.Status != http.StatusTooManyRequests || len(events) != 0 ||
				len(attempts) != 3 {
				t.Fatalf("attempts=%d events=%d error=%v", len(attempts), len(events), err)
			}

			for i, base := range []time.Duration{500 * time.Millisecond, time.Second} {
				delay := attempts[i+1].Sub(attempts[i])
				if delay < base-base/5 || delay > base+base/5 {
					t.Errorf("retry %d waited %v, want %v within 20%%", i+1, delay, base)
				}
			}
		},
	)
}

func TestGenericRateLimitRecovery(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			attempts := 0
			send := streamTransport(func(*http.Request) (*http.Response, error) {
				attempts++
				if attempts == 1 {
					response := genericRateLimitResponse()
					response.Header = http.Header{"Retry-After": {"3"}}

					return response, nil
				}

				const answer = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}]}}` + "\n"

				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(answer)),
				}, nil
			})
			backend := continuationTestBackend(t, send)
			var events generationEvents
			start := time.Now()
			result, err := runContinuationTest(t, backend, &events)
			if err != nil || result.FinishReason != "stop" || len(events) != 1 || attempts != 2 {
				t.Fatalf("attempts=%d events=%d error=%v", attempts, len(events), err)
			}

			if elapsed := time.Since(start); elapsed != 3*time.Second {
				t.Fatalf("waited %v, want the server's 3s delay", elapsed)
			}
		},
	)
}

func TestGenericRateLimitHonorsDeadline(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			attempts := 0
			send := streamTransport(func(*http.Request) (*http.Response, error) {
				attempts++

				return genericRateLimitResponse(), nil
			})
			backend := continuationTestBackend(t, send)
			ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
			defer cancel()

			prepared, err := prepareStream(ctx, "fixture-token", CodeAssistEnvelope{}, nil)
			if err != nil {
				t.Fatal(err)
			}

			var events generationEvents
			_, err = backend.executeStream(ctx, prepared, &events, nil)
			if !errors.Is(err, context.DeadlineExceeded) || attempts != 1 {
				t.Fatalf("attempts=%d error=%v, want deadline after one attempt", attempts, err)
			}
		},
	)
}

func genericRateLimitResponse() *http.Response {
	const body = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource has been exhausted (e.g. check quota)."}}`

	return &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

type generationEvents []render.Event

func (events *generationEvents) WriteEvent(event render.Event) error {
	*events = append(*events, event)

	return nil
}

func (*generationEvents) Flush() error { return nil }

func testGenerationRetry(t *testing.T) {
	var envelope CodeAssistEnvelope
	envelope.Request.Contents = []content{{Parts: []part{textPart("original")}}}
	var attempts [][]byte

	transport := streamTransport(func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}

		attempts = append(attempts, body)
		if len(attempts) == 1 {
			// A second encode would include this edit in the retry.
			envelope.Request.Contents[0].Parts[0] = textPart("changed")

			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"status":"UNAVAILABLE"}}`)),
			}, nil
		}

		if len(attempts) == 2 {
			const usage = `data: {"response":{"usageMetadata":{"promptTokenCount":20,"totalTokenCount":20}}}` + "\n"

			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(usage)),
			}, nil
		}

		const answer = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"totalTokenCount":4}}}` + "\n"

		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(answer)),
		}, nil
	})
	client, err := NewClient(ClientOptions{
		BaseURL:    "https://localhost",
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := prepareStream(t.Context(), "", envelope, nil); !errors.Is(
		err,
		errMissingAccessToken,
	) {
		t.Fatalf("missing token error = %v", err)
	}

	prepared, err := prepareStream(t.Context(), "fixture-token", envelope, nil)
	if err != nil {
		t.Fatal(err)
	}

	backend := Provider{client: client}
	var events generationEvents
	result, err := backend.executeStream(t.Context(), prepared, &events, nil)
	if err != nil || len(events) != 1 || result.FinishReason != "stop" ||
		result.Usage.TotalTokens != 4 {
		t.Fatalf("result %+v, events %v, error %v", result, events, err)
	}

	if len(attempts) != 3 || !bytes.Contains(attempts[0], []byte("original")) ||
		!bytes.Equal(attempts[0], attempts[1]) || !bytes.Equal(attempts[0], attempts[2]) {
		t.Fatalf(
			"expected three identical requests with original content, got %d attempts",
			len(attempts),
		)
	}
}
