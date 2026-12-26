package antigravity_test

import (
	"io"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/render"
)

func TestGeminiStreamEvents(t *testing.T) {
	for _, sep := range []string{"\n", "\r\n", "\r"} {
		lines := []string{
			": heartbeat",
			"id: 17",
			"event: message",
			`data: {"response":{`,
			": comment",
			`data:"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],`,
			`data: "usageMetadata":{"promptTokenCount":3,"totalTokenCount":4}}}`,
			"",
			"data: [DONE]",
			"",
			"data: invalid trailing data",
			"",
		}
		stream := strings.Join(lines, sep)
		var events streamRecorder
		result, err := antigravity.ReadStream(t.Context(), strings.NewReader(stream), &events)
		if err != nil {
			t.Fatalf("separator %q: %v", sep, err)
		}

		if len(events) != 1 || events[0] != (render.TextDelta{Text: "answer"}) ||
			result.FinishReason != "stop" || result.Usage.TotalTokens != 4 {
			t.Fatalf("separator %q: events %v, result %+v", sep, events, result)
		}
	}
}

type stagedStream struct {
	events *streamRecorder
	next   string
}

func (reader stagedStream) Read(buffer []byte) (int, error) {
	if len(*reader.events) == 0 {
		return 0, io.ErrNoProgress
	}

	return copy(buffer, reader.next), io.EOF
}

func TestGeminiAdjacentEvents(t *testing.T) {
	const first = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"first"}]}}]}}` + "\n"
	const last = `data: {"response":{"candidates":[{"finishReason":"STOP"}]}}` + "\n"

	var events streamRecorder
	second := stagedStream{events: &events, next: last}
	body := io.MultiReader(strings.NewReader(first), second)
	result, err := antigravity.ReadStream(t.Context(), body, &events)
	if err != nil || len(events) != 1 || result.FinishReason != "stop" {
		t.Fatalf("the first complete line must emit before the next read: %v", err)
	}
}
