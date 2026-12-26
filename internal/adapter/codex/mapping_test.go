package codex

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"goodkind.io/clyde/codexwire"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

func TestPrepareCLISeparatesHistoryFromTheCurrentTurn(t *testing.T) {
	var backend Provider
	var request resolver.ResolvedRequest
	request.Model = "example"
	request.Effort = resolver.EffortHigh
	request.OpenAI.ServiceTier = "fast"
	request.OpenAI.Reasoning = &openai.Reasoning{Summary: "detailed"}
	request.OpenAI.Text = json.RawMessage(
		`{"format":{"type":"json_schema","schema":{"type":"string"}}}`,
	)
	request.OpenAI.Messages = []openai.ChatMessage{
		{Role: "system", Content: json.RawMessage(`"Answer succinctly."`)},
		{Role: "user", Content: json.RawMessage(`"What is a cat?"`)},
		{Role: "assistant", Content: json.RawMessage(`"A small mammal."`)},
		{
			Role: "user",
			Content: json.RawMessage(
				`[
			{"type":"text","text":"Is this a cat?"},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,QQ==","detail":"high"}}
		]`,
			),
		},
	}

	input, err := backend.prepareCLI(request)
	if err != nil {
		t.Fatal(err)
	}

	start, err := json.Marshal(input.start)
	if err != nil {
		t.Fatal(err)
	}

	var isolation struct {
		Ephemeral    bool             `json:"ephemeral"`
		Isolated     bool             `json:"isolatedDynamicTools"`
		Environments []RPCEnvironment `json:"environments"`
		Base         string           `json:"baseInstructions"`
		Developer    *string          `json:"developerInstructions"`
	}
	if err := json.Unmarshal(start, &isolation); err != nil {
		t.Fatal(err)
	}

	if !isolation.Ephemeral || !isolation.Isolated || isolation.Environments == nil ||
		len(isolation.Environments) != 0 || isolation.Developer == nil ||
		isolation.Base != "Answer succinctly." {
		t.Fatalf("thread/start = %s", start)
	}

	if len(input.history) != 2 || input.history[0].Content.Text() != "What is a cat?" ||
		input.history[1].Content.Text() != "A small mammal." {
		t.Fatalf("history = %+v", input.history)
	}

	turn := input.turn
	if turn.Model != "example" || turn.ServiceTier != "priority" ||
		turn.Effort != ReasoningEffortHigh || turn.Summary != ReasoningSummaryDetailed ||
		string(turn.OutputSchema) != `{"type":"string"}` {
		t.Fatalf("turn controls = %+v", turn)
	}

	if len(turn.Input) != 2 || turn.Input[0].Text != "Is this a cat?" ||
		turn.Input[1].URL != "data:image/png;base64,QQ==" || turn.Input[1].Detail != "high" {
		t.Fatalf("turn prompt = %+v", turn.Input)
	}
}

func TestPrepareCLIReplaysFreeformToolCallAndResult(t *testing.T) {
	var backend Provider
	var request resolver.ResolvedRequest
	request.OpenAI.Messages = []openai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"Edit the file."`)},
	}
	request.OpenAI.Tools = []openai.Tool{
		{
			Type:     "custom",
			Function: openai.ToolFunctionSchema{Name: "edit"},
		},
	}

	input, err := backend.prepareCLI(request)
	if err != nil {
		t.Fatal(err)
	}

	if len(input.start.DynamicTools) != 1 ||
		string(input.start.DynamicTools[0].InputSchema) != string(openai.CustomToolInputSchema()) {
		t.Fatalf("tools = %+v", input.start.DynamicTools)
	}

	if _, err := input.toolCall(
		"call_other",
		"shell",
		json.RawMessage(`{"cmd":"pwd"}`),
	); err == nil {
		t.Fatal("accepted a tool the caller did not declare")
	}

	const arguments = `{"input":"line 1\nline 2"}`
	call, err := input.toolCall("call_edit", "edit", json.RawMessage(arguments))
	if err != nil {
		t.Fatal(err)
	}

	if call.Function.Arguments != "line 1\nline 2" || call.ID != "call_edit" {
		t.Fatalf("client tool call = %+v", call)
	}

	request.OpenAI.Messages = append(
		request.OpenAI.Messages,
		openai.ChatMessage{Role: "assistant", ToolCalls: []openai.ToolCall{call}},
		openai.ChatMessage{Role: "tool", ToolCallID: call.ID, Content: json.RawMessage(`"done"`)},
	)
	replay, err := backend.prepareCLI(request)
	if err != nil {
		t.Fatal(err)
	}

	if len(replay.history) != 3 || replay.history[0].Content.Text() != "Edit the file." ||
		replay.history[1].Type != codexwire.ItemTypeFunctionCall ||
		replay.history[1].Arguments != arguments || replay.history[1].CallID != call.ID ||
		replay.history[2].Type != codexwire.ItemTypeFunctionCallOutput ||
		replay.history[2].CallID != call.ID || codexwire.OutputText(
		replay.history[2].Output,
	) != "done" ||
		replay.turn.Input == nil || len(replay.turn.Input) != 0 {
		t.Fatalf("replay = %+v", replay)
	}
}

func TestPrepareCLIRejectsIncompleteHistory(t *testing.T) {
	var backend Provider
	var request resolver.ResolvedRequest
	request.OpenAI.Messages = []openai.ChatMessage{
		{Role: "tool", ToolCallID: "unknown", Content: json.RawMessage(`"done"`)},
	}
	_, err := backend.prepareCLI(request)
	var status *UpstreamStatusError
	if !errors.As(err, &status) || status.Status != http.StatusBadRequest {
		t.Fatalf("unmatched tool result error = %v", err)
	}
}

func TestPrepareCLIReplaysNativeCheckpointsInOrder(t *testing.T) {
	var backend Provider
	var request resolver.ResolvedRequest
	request.OpenAI.Input = json.RawMessage(
		`[
		{"type":"compaction","id":"cp_1","encrypted_content":"checkpoint"},
		{"type":"message","role":"user","content":"previous"},
		{"type":"reasoning","id":"rs_1","encrypted_content":"prior","summary":[{"type":"summary_text","text":"summary"}]},
		{"type":"message","role":"assistant","content":"answer"},
		{"type":"message","role":"user","content":"next"}
	]`,
	)
	request.OpenAI.Messages = []openai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"previous"`)},
		{Role: "assistant", Reasoning: "summary"},
		{Role: "assistant", Content: json.RawMessage(`"answer"`)},
		{Role: "user", Content: json.RawMessage(`"next"`)},
	}
	input, err := backend.prepareCLI(request)
	if err != nil {
		t.Fatal(err)
	}

	history := encodedCLIHistory(t, input)
	if len(history) != 4 || history[0].Type != openai.ResponsesInputTypeCompaction ||
		history[0].Encrypted != "checkpoint" || history[0].ID != "cp_1" ||
		openai.FlattenContent(history[1].Content) != "previous" ||
		history[2].Type != "reasoning" || history[2].Encrypted != "prior" || history[2].ID != "rs_1" ||
		len(history[2].Summary) != 1 || history[2].Summary[0].Text != "summary" ||
		openai.FlattenContent(history[3].Content) != "answer" ||
		input.turn.Input[0].Text != "next" {
		t.Fatalf("replay = %+v", input)
	}

	backend.cfg.Reasoning.RoundTripSummary = config.CodexRoundTripSummaryDrop
	hidden, err := backend.prepareCLI(request)
	if err != nil {
		t.Fatal(err)
	}

	reasoning := encodedCLIHistory(t, hidden)[2]
	if reasoning.Encrypted != "prior" || reasoning.Summary == nil || len(reasoning.Summary) != 0 {
		t.Fatal("Codex CLI must send an empty summary array when it omits visible reasoning")
	}

	backend.cfg.Reasoning.RoundTripEncrypted = config.CodexRoundTripEncryptedDrop
	redacted, err := backend.prepareCLI(request)
	if err != nil {
		t.Fatal(err)
	}

	for _, item := range encodedCLIHistory(t, redacted) {
		if item.Type == "reasoning" && item.Encrypted != "" {
			t.Fatal("Codex CLI ignored the encrypted reasoning policy")
		}
	}
}

func encodedCLIHistory(t *testing.T, input cliInput) []savedItem {
	t.Helper()

	data, err := json.Marshal(cliHistory{
		ThreadID: "thread",
		Items:    input.history,
	})
	if err != nil {
		t.Fatal(err)
	}

	var decoded struct {
		Items []savedItem `json:"items"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}

	return decoded.Items
}
