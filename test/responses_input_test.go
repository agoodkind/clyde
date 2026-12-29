package test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/antigravity"
)

func postInput(t *testing.T, listener, body string, status int) string {
	t.Helper()
	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"http://"+listener+"/v1/responses",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	if res.StatusCode != status {
		t.Fatalf("got %d, want %d: %s", res.StatusCode, status, data)
	}

	return strings.Join(res.Header.Values("X-Clyde-Warning"), " ") + string(data)
}

func generationText(t *testing.T, requests <-chan antigravity.CodeAssistRequest) string {
	t.Helper()
	var result strings.Builder
	select {
	case request := <-requests:
		for _, message := range request.Contents {
			for _, part := range message.Parts {
				if part.Text != nil {
					result.WriteString(*part.Text)
				}
			}
		}
	default:
		t.Fatal("Gemini did not receive a request")
	}

	return result.String()
}

func TestResponsesInputReaders(t *testing.T) {
	requests := make(chan antigravity.CodeAssistRequest, 1)
	listeners := agentAdapter(t, requests)
	const history = `[
		{"role":"user","content":"context"},
		{"type":"agent_message","author":"/root","recipient":"/root/check","content":[{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/check\nSender: /root\nPayload:\nadd two numbers"}]},
		{"type":"agent_message","author":"/root","recipient":"/root/check","content":[{"type":"input_text","text":"retry the calculation"}]},
		{"type":"agent_message","author":"/root/check","recipient":"/root","content":[{"type":"input_text","text":"Message Type: FINAL_ANSWER\nTask name: /root\nSender: /root/check\nPayload:\ncalculation complete"}]}
	]`
	const opaque = `[{"role":"user","content":"context"},{"type":"agent_message","author":"/root","recipient":"/root/check","content":[{"type":"input_text","text":"header"},{"type":"encrypted_content","encrypted_content":"private-value"}]}]`
	const unknown = `[{"role":"user","content":[{"type":"input_text","text":"keep this"},{"type":"future_part","text":"private-value"}]},{"type":"future_item"}]`

	for _, body := range []func(string) string{
		func(input string) string { return `{"model":"gemini-fixture","input":` + input + `}` },
		func(input string) string { return `{"input":` + input + `,"model":"gemini-fixture"}` },
	} {
		for _, listener := range listeners {
			result := postInput(t, listener, body(opaque), http.StatusBadRequest)
			if !strings.Contains(result, "input[1]") || strings.Contains(result, "private-value") {
				t.Fatalf("unexpected agent error: %s", result)
			}

			postInput(t, listener, body(history), http.StatusOK)
			remaining := generationText(t, requests)

			for _, fragment := range []string{
				"add two numbers",
				"retry the calculation",
				"calculation complete",
			} {
				if strings.Count(remaining, fragment) != 1 {
					t.Fatalf("expected one %q in %q", fragment, remaining)
				}

				_, remaining, _ = strings.Cut(remaining, fragment)
			}
		}

		rejection := postInput(t, listeners[0], body(unknown), http.StatusBadRequest)

		warnings := postInput(t, listeners[1], body(unknown), http.StatusOK)
		for _, result := range []string{rejection, warnings} {
			if !strings.Contains(result, "input[0].content[1]") ||
				strings.Contains(result, "private-value") {
				t.Fatalf("unexpected diagnostics: %s", result)
			}
		}

		if !strings.Contains(warnings, "future_item") ||
			!strings.Contains(generationText(t, requests), "keep this") {
			t.Fatalf("missing warning or supported text: %s", warnings)
		}
	}
}
