package antigravity_test

import (
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/render"
)

func TestGeminiBlockReason(t *testing.T) {
	const blocked = `data: {"response":{"promptFeedback":{"blockReason":"BLOCKLIST"}}}`
	var events streamRecorder
	result, err := antigravity.ReadStream(t.Context(), strings.NewReader(blocked), &events)
	if err != nil || result.FinishReason != "content_filter" || len(events) != 1 ||
		events[0] != (render.RefusalDelta{Text: "BLOCKLIST"}) {
		t.Fatalf("block returned %+v, events %v, error %v", result, events, err)
	}
}

func TestGeminiInvalidToolOutcome(t *testing.T) {
	for _, reason := range []string{"MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL"} {
		data := `data: {"response":{"candidates":[{"finishReason":"` + reason + `","content":{"parts":[{"functionCall":{"name":"bad"}}]}}]}}`
		var events streamRecorder
		_, err := antigravity.ReadStream(t.Context(), strings.NewReader(data), &events)
		if err == nil || len(events) != 0 {
			t.Errorf("%s returned events %v, error %v", reason, events, err)
		}
	}
}
