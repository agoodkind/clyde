package antigravity

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"goodkind.io/clyde/internal/adapter/render"
)

func TestRetryReusesEncodedGeneration(t *testing.T) {
	synctest.Test(t, testGenerationRetry)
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
