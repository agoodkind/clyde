package antigravity_test

import (
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/render"
)

func TestGeminiPartialArguments(t *testing.T) {
	const input = `data: {"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call1","name":"lookup"},"thoughtSignature":"signature"}]}}]}}

data: {"response":{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[{"stringValue":"{\"city\":"},{"stringValue":"\"Paris\"}"}]}}]},"finishReason":"STOP"}]}}

`

	var events streamRecorder
	result, err := antigravity.ReadStream(t.Context(), strings.NewReader(input), &events)
	if err != nil || result.ToolCallCount != 1 || result.FinishReason != "tool_calls" ||
		len(events) != 2 {
		t.Fatalf("partial call returned %+v, %v, %v", result, events, err)
	}

	delta, ok := events[0].(render.ToolCallDelta)
	if !ok || len(delta.ToolCalls) != 1 {
		t.Fatalf("unexpected events %v", events)
	}

	call := delta.ToolCalls[0]
	metadata, ok := events[1].(render.ReplayMetadata)
	if !ok {
		t.Fatalf("unexpected metadata %v", events[1])
	}

	signature := metadata.Part
	if call.ID != "call1" || call.Function.Name != "lookup" ||
		call.Function.Arguments != `{"city":"Paris"}` ||
		signature.Ref != "call1" ||
		signature.Signature != "signature" {
		t.Fatalf("call %+v, signature %+v", call, signature)
	}
}

func TestGeminiInvalidFragments(t *testing.T) {
	const header = `{"functionCall":{"id":"call1","name":"lookup"}}`
	const chunk = `{"functionCall":{"partialArgs":[{"stringValue":"{}"}]}}`

	for _, parts := range []string{
		chunk,
		header + `,{"functionCall":{"partialArgs":[{"stringValue":"{"}]}}`,
		header + `,{"functionCall":{"partialArgs":[{"numberValue":1}]}}`,
		header + `,{"functionCall":{"partialArgs":[{"jsonPath":"$.name","stringValue":"answer"}]}}`,
		header + `,{"functionCall":{"id":"other","partialArgs":[{"stringValue":"{}"}]}}`,
		header + `,{"functionCall":{"name":"other","partialArgs":[{"stringValue":"{}"}]}}`,
		header + `,{"functionCall":{"args":{},"partialArgs":[{"stringValue":"{}"}]}}`,
		header + `,{"functionCall":{"willContinue":true,"partialArgs":[{"stringValue":"{}"}]}}`,
		header + `,{"thoughtSignature":"other","functionCall":{"partialArgs":[{"stringValue":"{}"}]}}`,
	} {
		input := `data: {"response":{"candidates":[{"content":{"parts":[` + parts + `]},"finishReason":"STOP"}]}}`
		var events streamRecorder
		_, err := antigravity.ReadStream(t.Context(), strings.NewReader(input), &events)
		if err == nil || len(events) != 0 {
			t.Errorf(
				"invalid fragment sequence %s produced events %v, error %v",
				parts,
				events,
				err,
			)
		}
	}
}
