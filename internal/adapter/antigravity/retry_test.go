package antigravity

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
)

func TestRetryReusesEncodedGeneration(t *testing.T) {
	synctest.Test(t, testGenerationRetry)
}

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

		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	client, err := NewClient(ClientOptions{
		BaseURL:    "https://localhost",
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}

	backend := Provider{client: client}
	if _, err := backend.openStream(t.Context(), "", envelope, nil); !errors.Is(
		err,
		errMissingAccessToken,
	) {
		t.Fatalf("missing token error = %v", err)
	}

	response, err := backend.openStream(t.Context(), "fixture-token", envelope, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	if len(attempts) != 2 || !bytes.Contains(attempts[0], []byte("original")) ||
		!bytes.Equal(attempts[0], attempts[1]) {
		t.Fatalf(
			"expected two identical requests with original content, got %d attempts",
			len(attempts),
		)
	}
}
