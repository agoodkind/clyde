package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
)

func TestRateLimitRetriesPreserveAgentTask(t *testing.T) {
	synctest.Test(t, retryAgentTask)
}

func retryAgentTask(t *testing.T) {
	t.Helper()
	var input openai.InputProjection
	err := input.Read(
		json.RawMessage(
			`[{"type":"agent_message","author":"/root","recipient":"/root/worker","content":[{"type":"input_text","text":"calculate the checksum"}]}]`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}

	var request resolver.ResolvedRequest
	request.Model = "gemini-fixture"
	request.OpenAI.Messages = input.Messages
	body, err := BuildGenerateContent(request, false)
	if err != nil {
		t.Fatal(err)
	}

	var envelope CodeAssistEnvelope
	envelope.Request.GenerateContentRequest = body
	attempts := 0
	send := streamTransport(func(req *http.Request) (*http.Response, error) {
		attempts++
		data, readErr := io.ReadAll(req.Body)
		if readErr != nil {
			return nil, readErr
		}
		if bytes.Count(data, []byte("calculate the checksum")) != 1 {
			t.Errorf("attempt %d did not contain the assignment exactly once", attempts)
		}

		return genericRateLimitResponse(), nil
	})
	backend := continuationTestBackend(t, send)
	prepared, err := backend.prepareGeneration(
		t.Context(),
		"fixture-token",
		envelope,
		nil,
		EnvelopeMetadata{},
	)
	if err != nil {
		t.Fatal(err)
	}

	var events generationEvents
	_, err = backend.executeStream(t.Context(), prepared, &events, nil)
	upstream, ok := errors.AsType[*UpstreamError](err)
	if !ok || upstream.Status != http.StatusTooManyRequests || attempts != 3 {
		t.Fatalf("attempts=%d error=%v", attempts, err)
	}
}
