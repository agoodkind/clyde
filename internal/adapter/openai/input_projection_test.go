package openai

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProjectionReportsUnsupportedInput(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		item string
		path string
	}{
		{`{"type":"local_shell_call","action":{"type":"exec"}}`, "input[1]"},
		{`{"type":"image_generation_call","result":"private"}`, "input[1]"},
		{`{"type":"configuration_update","reasoning":{"effort":"high"}}`, "input[1]"},
		{`{"type":"compaction_trigger"}`, "input[1]"},
		{`{"type":"message","content":"private"}`, "input[1]"},
		{`{"type":"future_item","role":"user","content":"private"}`, "input[1]"},
		{
			`{"type":"function_call_output","call_id":"c","output":[{"type":"encrypted_content","encrypted_content":"private"}]}`,
			"input[1].output[0]",
		},
		{
			`{"type":"custom_tool_call_output","call_id":"c","output":[{"type":"unsupported","text":"private"}]}`,
			"input[1].output[0]",
		},
	} {
		var input InputProjection
		if err := input.Read(
			json.RawMessage(`[{"role":"user","content":"start"},` + test.item + `]`),
		); err != nil {
			t.Fatal(err)
		}

		if len(input.Omissions) != 1 || input.Omissions[0].Param != test.path ||
			strings.Contains(input.Omissions[0].Message, "private") {
			t.Fatalf("%s: got %+v", test.item, input.Omissions)
		}
	}
}

func TestProjectionPreservesRefusal(t *testing.T) {
	t.Parallel()

	var input InputProjection
	if err := input.Read(
		json.RawMessage(
			`[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I cannot do that."}]}]`,
		),
	); err != nil {
		t.Fatal(err)
	}

	if len(input.Messages) != 1 || len(input.Omissions) != 0 ||
		!strings.Contains(string(input.Messages[0].Content), "I cannot do that.") {
		t.Fatalf("missing refusal: %+v", input)
	}
}
