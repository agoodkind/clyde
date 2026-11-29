//go:build clyde_unit

package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"goodkind.io/clyde/codexwire"
	adaptermodel "goodkind.io/clyde/internal/adapter/model"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
)

type (
	ChatRequest        = adapteropenai.ChatRequest
	ChatMessage        = adapteropenai.ChatMessage
	Tool               = adapteropenai.Tool
	ToolFunctionSchema = adapteropenai.ToolFunctionSchema
	ToolCall           = adapteropenai.ToolCall
	ToolCallFunction   = adapteropenai.ToolCallFunction
	ResolvedAlias      = adaptermodel.ResolvedAlias
)

type managedPromptPlanForTest struct {
	System            string
	FullPrompt        string
	IncrementalPrompt string
	AssistantAnchor   string
}

func BuildRequest(
	req adapteropenai.ChatRequest,
	model adaptermodel.ResolvedAlias,
	effort string,
) HTTPTransportRequest {
	return BuildRequestWithConfig(req, codexResolvedForTest(model), effort, RequestBuilderConfig{})
}

// codexResolvedForTest projects the legacy ResolvedAlias fields these
// tests construct into the typed ResolvedRequest the codex request
// builder now consumes.
func codexResolvedForTest(model adaptermodel.ResolvedAlias) *adapterresolver.ResolvedRequest {
	// The production resolver always carries a non-empty wire model; these
	// older fixtures sometimes set only Alias and relied on the builder's
	// WireModel-to-Alias fallback, so reproduce that fallback here.
	wireModel := strings.TrimSpace(model.WireModel)
	if wireModel == "" {
		wireModel = model.Alias
	}

	resolved := &adapterresolver.ResolvedRequest{
		Provider: adaptermodel.BackendCodex,
		Family:   model.Profile,
		Model:    wireModel,
		Effort:   adapterresolver.Effort(model.Effort),
		ContextBudget: adapterresolver.ContextBudget{
			InputTokens:  model.Context,
			OutputTokens: model.MaxOutputTokens,
			TotalTokens:  model.Context,
		},
		Instructions:    model.Instructions,
		Alias:           model.Alias,
		MaxOutputTokens: model.MaxOutputTokens,
	}
	resolved.OpenAI.Model = model.Alias

	return resolved
}

const (
	EffortMedium = adaptermodel.EffortMedium
	EffortHigh   = adaptermodel.EffortHigh
	EffortXHigh  = adaptermodel.EffortXHigh
)

func mustRaw(s string) []byte {
	return []byte(s)
}

func buildManagedPromptPlanForTest(messages []ChatMessage) managedPromptPlanForTest {
	system, fullPrompt := buildPromptForTest(messages)
	lastAssistant := -1

	for idx, message := range slices.Backward(messages) {
		if strings.EqualFold(strings.TrimSpace(message.Role), "assistant") {
			lastAssistant = idx
			break
		}
	}

	incrementalMessages := messages
	assistantAnchor := ""
	if lastAssistant >= 0 {
		incrementalMessages = messages[lastAssistant+1:]
		assistantAnchor = strings.TrimSpace(
			SanitizeForUpstreamCache(adapteropenai.FlattenContent(messages[lastAssistant].Content)),
		)
	}

	_, incrementalPrompt := buildPromptForTest(incrementalMessages)
	incrementalPrompt = strings.TrimSpace(incrementalPrompt)
	if incrementalPrompt == "" {
		incrementalPrompt = strings.TrimSpace(fullPrompt)
	}

	return managedPromptPlanForTest{
		System:            system,
		FullPrompt:        strings.TrimSpace(fullPrompt),
		IncrementalPrompt: incrementalPrompt,
		AssistantAnchor:   assistantAnchor,
	}
}

func deriveCacheCreationTokensForTest(previousCachedInputTokens, currentCachedInputTokens int) int {
	derived := currentCachedInputTokens - previousCachedInputTokens
	if derived < 0 {
		return 0
	}

	return derived
}

func clientMetadataForTest(installationID, windowID string) *ClientMetadata {
	return ClientMetadataWithTurn(installationID, windowID, "")
}

func buildPromptForTest(messages []ChatMessage) (system, prompt string) {
	var sys []string
	var body []string

	for _, m := range messages {
		text := adapteropenai.FlattenContent(m.Content)
		switch strings.ToLower(m.Role) {
		case "system", "developer":
			if text != "" {
				sys = append(sys, text)
			}
		case "user":
			body = append(body, "user: "+text)
		case "assistant":
			body = append(body, "assistant: "+text)
		case "tool":
			body = append(body, "tool: "+text)
		default:
			body = append(body, m.Role+": "+text)
		}
	}

	return strings.Join(sys, "\n\n"), strings.Join(body, "\n\n")
}

func TestBuildCodexRequestIncludesReasoningEffort(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, EffortMedium)
	if out.Reasoning == nil {
		t.Fatalf("expected reasoning stanza")
	}

	if out.Reasoning.Effort != EffortMedium {
		t.Fatalf("reasoning.effort=%q want %q", out.Reasoning.Effort, EffortMedium)
	}

	if out.Reasoning.Summary != "auto" {
		t.Fatalf("reasoning.summary=%q want auto", out.Reasoning.Summary)
	}
}

func TestBuildCodexRequestUsesNormalizedUpstreamModel(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{
		Alias:     "clyde-gpt-5.4",
		WireModel: "gpt-5.4",
	}

	out := BuildRequest(req, model, "")
	if out.Model != "gpt-5.4" {
		t.Fatalf("model=%q want gpt-5.4", out.Model)
	}
}

func TestBuildCodexRequestUsesSparkModelSlug(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{
		Alias:     "clyde-gpt-5.3-codex-spark",
		WireModel: "gpt-5.3-codex-spark",
	}

	out := BuildRequest(req, model, "")
	if out.Model != "gpt-5.3-codex-spark" {
		t.Fatalf("model=%q want gpt-5.3-codex-spark", out.Model)
	}
}

func TestBuildCodexRequestUsesNativeModelAndRequestEffort(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{
		Alias:     "gpt-5.4",
		WireModel: "gpt-5.4",
	}

	out := BuildRequest(req, model, EffortXHigh)
	if out.Model != "gpt-5.4" {
		t.Fatalf("model=%q want gpt-5.4", out.Model)
	}

	if out.Reasoning == nil || out.Reasoning.Effort != EffortXHigh {
		t.Fatalf("reasoning = %+v want effort %q", out.Reasoning, EffortXHigh)
	}
}

func TestBuildCodexRequestDoesNotUseUnresolvedTopLevelReasoningEffort(t *testing.T) {
	req := ChatRequest{
		ReasoningEffort: "high",
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, "")
	if out.Reasoning != nil {
		t.Fatalf("Reasoning = %+v, want nil without a resolver-approved effort", out.Reasoning)
	}
}

func TestBuildCodexRequestUsesConfiguredDefaultReasoningSummary(t *testing.T) {
	req := ChatRequest{
		ReasoningEffort: "high",
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	resolved := codexResolvedForTest(ResolvedAlias{Alias: "gpt-5.4"})

	out := BuildRequestWithConfig(
		req,
		resolved,
		EffortHigh,
		RequestBuilderConfig{
			ReasoningSummary: "detailed",
		},
	)
	if out.Reasoning == nil {
		t.Fatalf("expected reasoning stanza")
	}

	if out.Reasoning.Effort != EffortHigh {
		t.Fatalf("effort=%q want %q", out.Reasoning.Effort, EffortHigh)
	}

	if out.Reasoning.Summary != "detailed" {
		t.Fatalf("summary=%q want detailed", out.Reasoning.Summary)
	}
}

func TestBuildCodexRequestAcceptsFullCodexReasoningEnums(t *testing.T) {
	req := ChatRequest{
		Reasoning: &adapteropenai.Reasoning{
			Effort:  "minimal",
			Summary: "concise",
		},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, "minimal")
	if out.Reasoning == nil {
		t.Fatalf("expected reasoning stanza")
	}

	if out.Reasoning.Effort != "minimal" {
		t.Fatalf("effort=%q want minimal", out.Reasoning.Effort)
	}

	if out.Reasoning.Summary != "concise" {
		t.Fatalf("summary=%q want concise", out.Reasoning.Summary)
	}
}

func TestBuildCodexRequestPreservesProviderOwnedReasoningEffort(t *testing.T) {
	for _, effort := range []string{"max", "ultra", "future-tier"} {
		t.Run(
			effort,
			func(t *testing.T) {
				req := ChatRequest{
					ReasoningEffort: effort,
					Messages: []ChatMessage{
						{
							Role:    "user",
							Content: json.RawMessage(`"hello"`),
						},
					},
				}
				model := ResolvedAlias{Alias: "gpt-future"}

				out := BuildRequest(req, model, effort)
				if out.Reasoning == nil || out.Reasoning.Effort != effort {
					t.Fatalf("reasoning = %+v, want effort %q", out.Reasoning, effort)
				}
			},
		)
	}
}

func TestBuildCodexRequestDoesNotUseUnresolvedNestedReasoningEffort(t *testing.T) {
	req := ChatRequest{
		Reasoning: &adapteropenai.Reasoning{Effort: "unvalidated-tier"},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-exact"}, "")
	if out.Reasoning != nil {
		t.Fatalf("Reasoning = %+v, want nil without a resolver-approved effort", out.Reasoning)
	}
}

func TestBuildCodexRequestUsesResponsesReasoningFields(t *testing.T) {
	req := ChatRequest{
		Include: []string{"reasoning.encrypted_content"},
		Reasoning: &adapteropenai.Reasoning{
			Effort:  "medium",
			Summary: "auto",
		},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, EffortMedium)
	if out.Reasoning == nil {
		t.Fatalf("expected reasoning stanza")
	}

	if out.Reasoning.Effort != EffortMedium {
		t.Fatalf("effort=%q want %q", out.Reasoning.Effort, EffortMedium)
	}

	if out.Reasoning.Summary != "auto" {
		t.Fatalf("summary=%q want auto", out.Reasoning.Summary)
	}

	if len(out.Include) != 1 || out.Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("include=%v", out.Include)
	}
}

// TestBuildCodexRequestOmitsNonCodexCLIWireFields pins that the three
// clyde-invented wire fields codex-cli never sends are absent from the
// serialized body, even when the inbound Cursor request supplies the
// corresponding hints. Output capping relies on the upstream server-side
// policy, exactly as codex-cli relies on it.
func TestBuildCodexRequestOmitsNonCodexCLIWireFields(t *testing.T) {
	maxCompletion := 4096
	req := ChatRequest{
		MaxComplTokens:       &maxCompletion,
		Truncation:           "auto",
		PromptCacheRetention: "24h",
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}

	for _, field := range []string{"max_completion_tokens", "truncation", "prompt_cache_retention"} {
		if _, present := payload[field]; present {
			t.Fatalf(
				"serialized body must not include codex-cli-foreign field %q: %v",
				field,
				payload[field],
			)
		}
	}
}

// TestBuildCodexRequestSerializesCodexCLIFaithfulEnvelope pins the
// codex-rs ResponsesApiRequest wire shape: the always-present fields
// serialize even at their zero value (`tools`, `include`, `tool_choice`,
// `parallel_tool_calls`), `reasoning` serializes `null` when unset, and
// the websocket session key never leaks into the body. Reference:
// research/codex/codex-rs/codex-api/src/common.rs ResponsesApiRequest.
func TestBuildCodexRequestSerializesCodexCLIFaithfulEnvelope(t *testing.T) {
	// No tools, no reasoning effort: tools must still be `[]`,
	// reasoning must still be `null`, and the default round-trip lever
	// still requests encrypted reasoning.
	req := ChatRequest{
		Metadata: mustRaw(`{"conversation_id":"thread-xyz"}`),
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	if out.Reasoning != nil {
		t.Fatalf("expected nil reasoning without an effort, got %+v", out.Reasoning)
	}

	if out.WebsocketSessionKey == "" {
		t.Fatalf("expected websocket session key populated for keyed conversation")
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	raw := string(encoded)
	if !strings.Contains(raw, `"tools":[]`) {
		t.Fatalf("tools must serialize as []: %s", raw)
	}

	if !strings.Contains(raw, `"include":["reasoning.encrypted_content"]`) {
		t.Fatalf("include must request encrypted reasoning: %s", raw)
	}

	if !strings.Contains(raw, `"tool_choice":"auto"`) {
		t.Fatalf("tool_choice must serialize: %s", raw)
	}

	if !strings.Contains(raw, `"parallel_tool_calls":`) {
		t.Fatalf("parallel_tool_calls must serialize: %s", raw)
	}

	if !strings.Contains(raw, `"reasoning":null`) {
		t.Fatalf("reasoning must serialize as null when unset: %s", raw)
	}

	var payload map[string]any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}

	if _, present := payload["previous_response_id"]; present {
		t.Fatalf(
			"body must not include previous_response_id (store=false): %v",
			payload["previous_response_id"],
		)
	}

	if _, present := payload["WebsocketSessionKey"]; present {
		t.Fatalf("websocket session key must never serialize into the body")
	}
}

func TestBuildCodexRequestMapsFastServiceTierToPriority(t *testing.T) {
	req := ChatRequest{
		Metadata: mustRaw(`{"service_tier":"fast"}`),
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	if out.ServiceTier != "priority" {
		t.Fatalf("service_tier=%q want priority", out.ServiceTier)
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}

	if got, _ := payload["service_tier"].(string); got != "priority" {
		t.Fatalf("serialized service_tier=%q want priority", got)
	}
}

func TestBuildCodexRequestPreservesFlexServiceTier(t *testing.T) {
	req := ChatRequest{
		Metadata: mustRaw(`{"service_tier":"flex"}`),
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	if out.ServiceTier != "flex" {
		t.Fatalf("service_tier=%q want flex", out.ServiceTier)
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}

	if got, _ := payload["service_tier"].(string); got != "flex" {
		t.Fatalf("serialized service_tier=%q want flex", got)
	}
}

func TestBuildCodexRequestReplaysAssistantTurnsAsOutputText(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"question"`),
			},
			{
				Role:    "assistant",
				Content: json.RawMessage(`"answer"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, "")
	foundOutput := false

	for _, item := range out.Input {
		if codexInputContentType(item) == codexwire.ContentItemOutputText {
			foundOutput = true
		}

		if strings.Contains(codexInputContentText(item), "<permissions_instructions>") ||
			strings.Contains(codexInputContentText(item), "<environment_context>") {
			t.Fatalf("unexpected Clyde-injected context: %#v", out.Input)
		}
	}

	if !foundOutput {
		t.Fatalf("expected assistant output_text in %#v", out.Input)
	}
}

func TestBuildCodexRequestForwardsCursorInstructionsBeforeFinalUserTurn(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{Role: "system", Content: mustRaw(`"system rules"`)},
			{Role: "user", Content: mustRaw(`"first"`)},
			{Role: "assistant", Content: mustRaw(`"second"`)},
			{Role: "user", Content: mustRaw(`"write the file"`)},
		},
	}

	out := BuildRequest(
		req,
		ResolvedAlias{Alias: "gpt-5.4", Instructions: "model base instructions"},
		"",
	)
	if got := out.Input[0].Role; got != "user" {
		t.Fatalf("role[0]=%q want user", got)
	}

	if got := out.Input[1].Role; got != "assistant" {
		t.Fatalf("role[1]=%q want assistant", got)
	}

	if got := out.Input[2].Role; got != "user" {
		t.Fatalf("role[2]=%q want final user", got)
	}

	if out.Instructions != "model base instructions\n\nsystem rules" {
		t.Fatalf("instructions=%q want model instructions before caller rules", out.Instructions)
	}

	if strings.Contains(out.Instructions, "<permissions_instructions>") ||
		strings.Contains(out.Instructions, "<tool_calling_instructions>") ||
		strings.Contains(out.Instructions, "<environment_context>") {
		t.Fatalf("instructions contain Clyde-injected prompt material: %q", out.Instructions)
	}

	if content := codexInputContentText(out.Input[2]); content != "write the file" {
		t.Fatalf("final user content=%q", content)
	}
}

func TestBuildCodexRequestPreservesChatImageParts(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role: "user",
				Content: mustRaw(
					`[
				{"type":"text","text":"what is in this image?"},
				{"type":"image_url","image_url":{"url":"data:image/png;base64,abc123","detail":"high"}}
			]`,
				),
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var sawText, sawImage bool

	for _, item := range out.Input {
		if item.Role != "user" {
			continue
		}

		for _, part := range codexInputContentParts(item) {
			switch part.Type {
			case codexwire.ContentItemInputText:
				if part.Text == "what is in this image?" {
					sawText = true
				}

				if strings.Contains(part.Text, "[image]") {
					t.Fatalf("image collapsed into text part: %#v", part)
				}
			case codexwire.ContentItemInputImage:
				if part.ImageURL == "data:image/png;base64,abc123" && part.Detail == "high" {
					sawImage = true
				}
			}
		}
	}

	if !sawText || !sawImage {
		t.Fatalf("sawText=%v sawImage=%v input=%#v", sawText, sawImage, out.Input)
	}
}

func TestBuildCodexRequestPreservesResponsesInputImageParts(t *testing.T) {
	req := ChatRequest{
		Input: mustRaw(
			`[
			{
				"type":"message",
				"role":"user",
				"content":[
					{"type":"input_text","text":"describe this"},
					{"type":"input_image","image_url":"https://example.test/image.png","detail":"low"}
				]
			}
		]`,
		),
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var sawText, sawImage bool

	for _, item := range out.Input {
		if item.Role != "user" {
			continue
		}

		for _, part := range codexInputContentParts(item) {
			switch part.Type {
			case codexwire.ContentItemInputText:
				if part.Text == "describe this" {
					sawText = true
				}
			case codexwire.ContentItemInputImage:
				if part.ImageURL == "https://example.test/image.png" && part.Detail == "low" {
					sawImage = true
				}
			}
		}
	}

	if !sawText || !sawImage {
		t.Fatalf("sawText=%v sawImage=%v input=%#v", sawText, sawImage, out.Input)
	}
}

func TestBuildCodexRequestDoesNotInjectClydePrompts(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: mustRaw(`"hello"`)}},
	}
	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	if out.Instructions != "" {
		t.Fatalf(
			"instructions=%q want empty without Cursor-provided instructions",
			out.Instructions,
		)
	}

	for _, item := range out.Input {
		if item.Role == "developer" {
			t.Fatalf("unexpected Clyde developer context: %v", item)
		}
	}
}

func TestBuildCodexRequestPrependsModelInstructions(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{Role: "system", Content: mustRaw(`"caller system rules"`)},
			{Role: "user", Content: mustRaw(`"hello"`)},
		},
	}
	out := BuildRequest(
		req,
		ResolvedAlias{Alias: "gpt-5.4", Instructions: "model base instructions"},
		"",
	)
	if out.Instructions != "model base instructions\n\ncaller system rules" {
		t.Fatalf("instructions=%q", out.Instructions)
	}
}

func TestBuildCodexRequestForwardsCursorProvidedDeveloperContentAsInstructions(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{Role: "system", Content: mustRaw(`"cursor system rules"`)},
			{Role: "developer", Content: mustRaw(`"cursor developer rules"`)},
			{Role: "user", Content: mustRaw(`"hello"`)},
		},
	}
	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var developerText strings.Builder

	for _, item := range out.Input {
		if item.Role != "developer" {
			continue
		}

		for _, part := range codexInputContentParts(item) {
			if part.Text != "" {
				developerText.WriteString(part.Text)
			}
		}
	}

	gotDeveloperText := developerText.String()
	if gotDeveloperText != "" {
		t.Fatalf("unexpected duplicated developer context=%q", gotDeveloperText)
	}

	if !strings.Contains(out.Instructions, "cursor system rules") ||
		!strings.Contains(out.Instructions, "cursor developer rules") {
		t.Fatalf("instructions=%q", out.Instructions)
	}

	if strings.Contains(out.Instructions, "<permissions_instructions>") ||
		strings.Contains(out.Instructions, "<environment_context>") {
		t.Fatalf("instructions contain Clyde-injected prompt material: %q", out.Instructions)
	}
}

func TestBuildCodexRequestDoesNotInjectPlanModeInstructionPrefix(t *testing.T) {
	req := ChatRequest{
		Tools: []Tool{
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name: "CreatePlan",
				},
			},
		},
		Messages: []ChatMessage{{Role: "user", Content: mustRaw(`"draft the plan"`)}},
	}
	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	if strings.Contains(out.Instructions, "Plan Mode") ||
		strings.Contains(out.Instructions, "Only edit markdown files") {
		t.Fatalf("instructions still contain Clyde plan mode prefix: %q", out.Instructions)
	}
}

func TestBuildCodexRequestIncludesToolsAndParallelToolCalls(t *testing.T) {
	parallel := true
	req := ChatRequest{
		ParallelTools: &parallel,
		Tools: []Tool{
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:        "write_file",
					Description: "Write a file.",
					Parameters: mustRaw(
						`{"type":"object","properties":{"path":{"type":"string"}}}`,
					),
				},
			},
		},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: mustRaw(`"write it"`),
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	if len(out.Tools) != 1 {
		t.Fatalf("tools len=%d want 1", len(out.Tools))
	}

	tool := out.Tools[0]
	if tool.Type != codexwire.ToolSpecTypeFunction || tool.Name != "write_file" {
		t.Fatalf("tool=%+v", tool)
	}

	if out.ToolChoice != "auto" {
		t.Fatalf("tool_choice=%q want auto", out.ToolChoice)
	}

	if !out.ParallelToolCalls {
		t.Fatalf("parallel_tool_calls=false want true")
	}
}

func TestBuildCodexRequestPassesThroughCursorToolNames(t *testing.T) {
	req := ChatRequest{
		Tools: []Tool{
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:        "ReadFile",
					Description: "Read a file.",
					Parameters: mustRaw(
						`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`,
					),
				},
			},
		},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: mustRaw(`"read it"`),
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	tool := out.Tools[0]
	if tool.Name != "ReadFile" {
		t.Fatalf("tool=%+v", tool)
	}
}

func TestBuildCodexRequestPassesThroughShellAndApplyPatchFunctionTools(t *testing.T) {
	req := ChatRequest{
		Tools: []Tool{
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Shell",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "ApplyPatch",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "ReadFile",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
		},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: mustRaw(`"Please write your answer to a markdown file on disk"`),
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var sawShell, sawApplyPatch, sawReadFile bool

	for _, tool := range out.Tools {
		switch {
		case tool.Type == codexwire.ToolSpecTypeFunction && tool.Name == "Shell":
			sawShell = true
		case tool.Type == codexwire.ToolSpecTypeFunction && tool.Name == "ApplyPatch":
			sawApplyPatch = true
		case tool.Type == codexwire.ToolSpecTypeFunction && tool.Name == "ReadFile":
			sawReadFile = true
		case tool.Name == "shell_command" || tool.Name == "apply_patch":
			t.Fatalf("tool was translated instead of passed through: %+v", tool)
		}
	}

	if !sawShell || !sawApplyPatch || !sawReadFile {
		t.Fatalf(
			"tool passthrough Shell=%v ApplyPatch=%v ReadFile=%v tools=%+v",
			sawShell,
			sawApplyPatch,
			sawReadFile,
			out.Tools,
		)
	}
}

func TestBuildCodexRequestPreservesCursorProductToolsForWriteIntent(t *testing.T) {
	req := ChatRequest{
		Tools: []Tool{
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Read",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "ReadFile",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Grep",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Write",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "StrReplace",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "ApplyPatch",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "WebSearch",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Subagent",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Task",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "SwitchMode",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "CreatePlan",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "CallMcpTool",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
		},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: mustRaw(`"Please write your answer to a markdown file on disk"`),
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var names []string

	for _, tool := range out.Tools {
		if tool.Name != "" {
			names = append(names, tool.Name)
		}
	}

	got := strings.Join(names, ",")

	for _, want := range []string{
		"Read",
		"ReadFile",
		"Grep",
		"Write",
		"StrReplace",
		"ApplyPatch",
		"WebSearch",
		"Subagent",
		"Task",
		"SwitchMode",
		"CreatePlan",
		"CallMcpTool",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("tool names=%q missing %q", got, want)
		}
	}
}

func TestBuildCodexRequestPreservesCurrentCursorEditToolsForWriteIntent(t *testing.T) {
	req := ChatRequest{
		Tools: []Tool{
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Read",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Write",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "StrReplace",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Task",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
		},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: mustRaw(`"Implement this by editing the source files"`),
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var names []string

	for _, tool := range out.Tools {
		if tool.Name != "" {
			names = append(names, tool.Name)
		}
	}

	got := strings.Join(names, ",")

	for _, want := range []string{"Read", "Write", "StrReplace", "Task"} {
		if !strings.Contains(got, want) {
			t.Fatalf("tool names=%q missing %q", got, want)
		}
	}
}

func TestBuildCodexRequestPreservesUnknownToolsForWriteIntent(t *testing.T) {
	req := ChatRequest{
		Tools: []Tool{
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "ReadFile",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "UntrustedCustomTool",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
		},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: mustRaw(`"Please write your answer to a markdown file on disk"`),
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var names []string

	for _, tool := range out.Tools {
		if tool.Name != "" {
			names = append(names, tool.Name)
		}
	}

	got := strings.Join(names, ",")
	if got != "ReadFile,UntrustedCustomTool" {
		t.Fatalf("tool names=%q", got)
	}
}

func TestBuildCodexRequestReplaysNativeShellAndApplyPatchHistory(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "assistant",
				Content: mustRaw(`""`),
				ToolCalls: []ToolCall{
					{
						Index: 0,
						ID:    "call_shell",
						Type:  "function",
						Function: ToolCallFunction{
							Name:      "Shell",
							Arguments: `{"command":"pwd","working_directory":"/repo","block_until_ms":1000}`,
						},
					},
					{
						Index: 1,
						ID:    "call_patch",
						Type:  "function",
						Function: ToolCallFunction{
							Name:      "ApplyPatch",
							Arguments: `{"input":"*** Begin Patch\n*** Add File: out.md\n+ok\n*** End Patch\n"}`,
						},
					},
				},
			},
			{Role: "tool", ToolCallID: "call_shell", Content: mustRaw(`"ok"`)},
			{Role: "tool", ToolCallID: "call_patch", Content: mustRaw(`"Success"`)},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var sawShellCall, sawShellOutput, sawPatchCall, sawPatchOutput bool

	for _, item := range out.Input {
		switch codexItemTypeString(item) {
		case codexwire.ItemTypeFunctionCall:
			switch item.CallID {
			case "call_shell":
				if item.Name != "Shell" {
					t.Fatalf("shell call name=%q", item.Name)
				}

				if !strings.Contains(item.Arguments, `"command":"pwd"`) {
					t.Fatalf("shell command call=%+v", item)
				}

				sawShellCall = true
			case "call_patch":
				if item.Name != "ApplyPatch" ||
					!strings.Contains(item.Arguments, "*** Begin Patch") {
					t.Fatalf("patch call=%+v", item)
				}

				sawPatchCall = true
			}
		case codexwire.ItemTypeFunctionCallOutput:
			switch item.CallID {
			case "call_shell":
				sawShellOutput = true
			case "call_patch":
				sawPatchOutput = true
			}
		}
	}

	if !sawShellCall || !sawShellOutput || !sawPatchCall || !sawPatchOutput {
		t.Fatalf(
			"shell_call=%v shell_output=%v patch_call=%v patch_output=%v input=%+v",
			sawShellCall,
			sawShellOutput,
			sawPatchCall,
			sawPatchOutput,
			out.Input,
		)
	}
}

func TestBuildCodexRequestSerializesAssistantToolCallsAndToolOutputs(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "assistant",
				Content: mustRaw(`""`),
				ToolCalls: []ToolCall{
					{
						Index: 0,
						ID:    "call_1",
						Type:  "function",
						Function: ToolCallFunction{
							Name:      "ReadFile",
							Arguments: `{"path":"out.md"}`,
						},
					},
				},
			},
			{
				Role:       "tool",
				ToolCallID: "call_1",
				Content:    mustRaw(`"ok"`),
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var sawCall, sawOutput bool

	for _, item := range out.Input {
		switch codexItemTypeString(item) {
		case codexwire.ItemTypeFunctionCall:
			sawCall = true
			if item.Name != "ReadFile" {
				t.Fatalf("function_call name=%q want ReadFile", item.Name)
			}
		case codexwire.ItemTypeFunctionCallOutput:
			sawOutput = true
			if item.CallID != "call_1" {
				t.Fatalf("call_id=%q want call_1", item.CallID)
			}
		}
	}

	if !sawCall {
		t.Fatalf("expected function_call in %#v", out.Input)
	}

	if !sawOutput {
		t.Fatalf("expected function_call_output in %#v", out.Input)
	}
}

func TestBuildCodexRequestProjectsLongChatToolIDs(t *testing.T) {
	longCallID := "call_" + strings.Repeat("a", 79)
	secondLongCallID := "call_" + strings.Repeat("b", 79)
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "assistant",
				Content: mustRaw(`""`),
				ToolCalls: []ToolCall{
					{
						ID:       longCallID,
						Type:     "function",
						Function: ToolCallFunction{Name: "ApplyPatch", Arguments: `{}`},
					},
					{
						ID:       secondLongCallID,
						Type:     "function",
						Function: ToolCallFunction{Name: "ReadFile", Arguments: `{}`},
					},
				},
			},
			{Role: "tool", ToolCallID: longCallID, Content: mustRaw(`"applied"`)},
			{Role: "tool", ToolCallID: secondLongCallID, Content: mustRaw(`"read"`)},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	callIDs := make(map[string]string)
	outputIDs := make([]string, 0, 2)

	for _, item := range out.Input {
		switch item.Type {
		case codexwire.ItemTypeFunctionCall:
			callIDs[item.Name] = item.CallID
		case codexwire.ItemTypeFunctionCallOutput:
			outputIDs = append(outputIDs, item.CallID)
		}
	}

	applyPatchID := callIDs["ApplyPatch"]
	readFileID := callIDs["ReadFile"]
	if applyPatchID == longCallID || readFileID == secondLongCallID {
		t.Fatalf("long tool ids must not pass through: calls=%v", callIDs)
	}

	if len(applyPatchID) > 64 || len(readFileID) > 64 {
		t.Fatalf("projected IDs exceed Codex limit: %q, %q", applyPatchID, readFileID)
	}

	if applyPatchID == readFileID {
		t.Fatalf("distinct source IDs collided: %q", applyPatchID)
	}

	if len(outputIDs) != 2 || outputIDs[0] != applyPatchID || outputIDs[1] != readFileID {
		t.Fatalf("output IDs=%q want paired call IDs %q, %q", outputIDs, applyPatchID, readFileID)
	}
}

func TestBuildCodexRequestKeepsCompliantIDWhenLongIDProjectsToIt(t *testing.T) {
	longCallID := "call_" + strings.Repeat("e", 79)
	digest := sha256.Sum256([]byte(longCallID))
	compliantCallID := "call_" + hex.EncodeToString(
		digest[:],
	)[:codexToolCallIDMaxLength-len("call_")]
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "assistant",
				Content: mustRaw(`""`),
				ToolCalls: []ToolCall{
					{
						ID:       longCallID,
						Type:     "function",
						Function: ToolCallFunction{Name: "ApplyPatch", Arguments: `{}`},
					},
					{
						ID:       compliantCallID,
						Type:     "function",
						Function: ToolCallFunction{Name: "ReadFile", Arguments: `{}`},
					},
				},
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	for _, item := range out.Input {
		if item.Type == codexwire.ItemTypeFunctionCall && item.Name == "ReadFile" &&
			item.CallID != compliantCallID {
			t.Fatalf("compliant ID changed: got %q want %q", item.CallID, compliantCallID)
		}
	}
}

func TestBuildCodexRequestKeepsCompliantResponsesIDWhenLongIDProjectsToIt(t *testing.T) {
	longCallID := "call_" + strings.Repeat("f", 79)
	digest := sha256.Sum256([]byte(longCallID))
	compliantCallID := "call_" + hex.EncodeToString(
		digest[:],
	)[:codexToolCallIDMaxLength-len("call_")]
	req := ChatRequest{
		Input: mustRaw(
			`[
		{"type":"function_call","call_id":"` + longCallID + `","name":"ApplyPatch","arguments":"{}"},
		{"type":"function_call","call_id":"` + compliantCallID + `","name":"ReadFile","arguments":"{}"}
	]`,
		),
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	for _, item := range out.Input {
		if item.Type == codexwire.ItemTypeFunctionCall && item.Name == "ReadFile" &&
			item.CallID != compliantCallID {
			t.Fatalf("compliant Responses ID changed: got %q want %q", item.CallID, compliantCallID)
		}
	}
}

func TestBuildCodexRequestProjectsLongResponsesToolIDs(t *testing.T) {
	longCallID := "call_" + strings.Repeat("c", 79)
	compliantCallID := "call_short"
	req := ChatRequest{
		Input: mustRaw(
			`[
		{"type":"function_call","call_id":"` + longCallID + `","name":"ApplyPatch","arguments":"{}"},
		{"type":"function_call_output","call_id":"` + longCallID + `","output":"applied"},
		{"type":"function_call","call_id":"` + compliantCallID + `","name":"ReadFile","arguments":"{}"},
		{"type":"function_call_output","call_id":"` + compliantCallID + `","output":"read"}
	]`,
		),
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4"}, "")
	var projectedCallID, projectedOutputID, shortCallID, shortOutputID string

	for _, item := range out.Input {
		switch item.Type {
		case codexwire.ItemTypeFunctionCall:
			if item.Name == "ApplyPatch" {
				projectedCallID = item.CallID
			} else if item.Name == "ReadFile" {
				shortCallID = item.CallID
			}
		case codexwire.ItemTypeFunctionCallOutput:
			if item.CallID == compliantCallID {
				shortOutputID = item.CallID
			} else {
				projectedOutputID = item.CallID
			}
		}
	}

	if projectedCallID == longCallID || len(projectedCallID) > 64 {
		t.Fatalf("projected Responses call ID=%q", projectedCallID)
	}

	if projectedOutputID != projectedCallID {
		t.Fatalf(
			"Responses output ID=%q want paired call ID %q",
			projectedOutputID,
			projectedCallID,
		)
	}

	if shortCallID != compliantCallID || shortOutputID != compliantCallID {
		t.Fatalf("compliant ID changed: call=%q output=%q", shortCallID, shortOutputID)
	}
}

func TestBuildCodexRequestPreservesResponsesInputToolHistory(t *testing.T) {
	req := ChatRequest{
		Input: mustRaw(
			`[
			{"role":"system","content":[{"type":"input_text","text":"system rules"}]},
			{"role":"user","content":[{"type":"input_text","text":"Please write your answer to a markdown file on disk"}]},
			{"role":"assistant","content":[{"type":"output_text","text":"I will inspect markdown files."}]},
			{"type":"function_call","call_id":"call_glob","name":"Glob","arguments":"{\"glob_pattern\":\"*.md\",\"target_directory\":\"/repo\"}"},
			{"type":"function_call_output","call_id":"call_glob","output":[{"type":"input_text","text":"Result of search in '/repo' (total 1 files):\n- README.md\n"}]},
			{"role":"assistant","content":[{"type":"output_text","text":"I found one markdown file and will now write a new one."}]},
			{"type":"function_call","call_id":"call_shell","name":"Shell","arguments":"{\"command\":\"pwd\",\"working_directory\":\"/repo\",\"block_until_ms\":1000}"},
			{"type":"function_call_output","call_id":"call_shell","output":[{"type":"input_text","text":"Exit code: 0\n/repo\n"}]}
		]`,
		),
		Tools: []Tool{
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Shell",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "Glob",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
			{
				Type: "function",
				Function: ToolFunctionSchema{
					Name:       "ApplyPatch",
					Parameters: mustRaw(`{"type":"object"}`),
				},
			},
		},
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4", WireModel: "gpt-5.4"}, "")
	var sawGlobCall, sawGlobOutput, sawShellCommand, sawShellOutput bool

	for _, item := range out.Input {
		switch codexItemTypeString(item) {
		case codexwire.ItemTypeMessage:
			if item.Role == "developer" {
				t.Fatalf("unexpected duplicated developer context in input: %+v", item)
			}
		case codexwire.ItemTypeFunctionCall:
			switch item.CallID {
			case "call_glob":
				sawGlobCall = true
				if item.Name != "Glob" {
					t.Fatalf("glob call name=%q", item.Name)
				}
			case "call_shell":
				sawShellCommand = true
				if item.Name != "Shell" {
					t.Fatalf("shell call name=%q", item.Name)
				}

				if !strings.Contains(item.Arguments, `"command":"pwd"`) {
					t.Fatalf("shell arguments=%q", item.Arguments)
				}
			}
		case codexwire.ItemTypeFunctionCallOutput:
			outputText := codexwire.OutputText(item.Output)
			switch item.CallID {
			case "call_glob":
				sawGlobOutput = strings.Contains(outputText, "README.md")
			case "call_shell":
				sawShellOutput = strings.Contains(outputText, "/repo")
			}
		}
	}

	if out.Instructions != "system rules" {
		t.Fatalf("instructions=%q want Cursor-provided system rules", out.Instructions)
	}

	if !sawGlobCall || !sawGlobOutput || !sawShellCommand || !sawShellOutput {
		t.Fatalf(
			"glob_call=%v glob_output=%v shell_call=%v shell_output=%v input=%+v",
			sawGlobCall,
			sawGlobOutput,
			sawShellCommand,
			sawShellOutput,
			out.Input,
		)
	}
}

func TestBuildCodexRequestAddsEncryptedReasoningIncludeAutomatically(t *testing.T) {
	req := ChatRequest{
		Reasoning: &adapteropenai.Reasoning{
			Effort: "medium",
		},
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, "")
	if len(out.Include) != 1 || out.Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("include=%v", out.Include)
	}
}

func TestBuildCodexRequestIncludesEncryptedReasoningForDefaultRoundTripLever(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.5"}

	out := BuildRequest(req, model, "")
	if out.Reasoning != nil {
		t.Fatalf("reasoning=%+v want nil", out.Reasoning)
	}

	if len(out.Include) != 1 || out.Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("include=%v", out.Include)
	}
}

func TestBuildCodexRequestOmitsEncryptedReasoningIncludeWhenRoundTripDrop(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.5"}

	out := BuildRequestWithConfig(
		req,
		codexResolvedForTest(model),
		"",
		RequestBuilderConfig{
			RoundTripEncrypted: RoundTripEncryptedDrop,
		},
	)
	if out.Reasoning != nil {
		t.Fatalf("reasoning=%+v want nil", out.Reasoning)
	}

	if len(out.Include) != 0 {
		t.Fatalf("include=%v want empty", out.Include)
	}
}

func TestBuildCodexRequestUsesStablePromptCacheKeyFromMetadata(t *testing.T) {
	req := ChatRequest{
		Metadata: mustRaw(`{"conversation_id":"thread-123"}`),
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, "")
	if out.PromptCache != "meta:thread-123" {
		t.Fatalf("prompt_cache_key=%q want %q", out.PromptCache, "meta:thread-123")
	}

	if out.WebsocketSessionKey != "meta:thread-123" {
		t.Fatalf("websocket session key=%q want %q", out.WebsocketSessionKey, "meta:thread-123")
	}
}

func TestBuildCodexRequestDoesNotUseAccountUserAsSessionKey(t *testing.T) {
	req := ChatRequest{
		User: "github|user_123",
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"same account, distinct chat"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, "")
	if strings.HasPrefix(out.PromptCache, "user:") {
		t.Fatalf(
			"prompt_cache_key=%q must not use account-level user as conversation key",
			out.PromptCache,
		)
	}

	if !strings.HasPrefix(out.PromptCache, "fingerprint:") {
		t.Fatalf("prompt_cache_key=%q want fingerprint fallback", out.PromptCache)
	}

	if out.WebsocketSessionKey != "" {
		t.Fatalf(
			"websocket session key=%q want empty for account/content-derived identity",
			out.WebsocketSessionKey,
		)
	}
}

func TestBuildCodexRequestDoesNotUseContentFingerprintAsSessionKey(t *testing.T) {
	req := ChatRequest{
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"same first prompt can start unrelated chats"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, "")
	if !strings.HasPrefix(out.PromptCache, "fingerprint:") {
		t.Fatalf("prompt_cache_key=%q want fingerprint fallback", out.PromptCache)
	}

	if out.WebsocketSessionKey != "" {
		t.Fatalf(
			"websocket session key=%q want empty for content fingerprint",
			out.WebsocketSessionKey,
		)
	}
}

func TestBuildCodexRequestFromCapturedWriteReplay(t *testing.T) {
	raw, err := os.ReadFile("../testdata/codex_write_answer_request.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	var req ChatRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}

	out := BuildRequest(req, ResolvedAlias{Alias: "gpt-5.4", WireModel: "gpt-5.4"}, "")
	if len(out.Tools) == 0 {
		t.Fatalf("expected tools")
	}

	if out.PromptCache == "" {
		t.Fatalf("expected prompt cache key")
	}

	for _, item := range out.Input {
		text := codexInputContentText(item)
		if strings.Contains(text, "<permissions_instructions>") ||
			strings.Contains(text, "<environment_context>") {
			t.Fatalf("unexpected Clyde-injected context: %q", text)
		}
	}
}

func TestBuildCodexRequestPrefersCursorConversationPromptCacheKey(t *testing.T) {
	req := ChatRequest{
		User:     "user-1",
		Metadata: mustRaw(`{"cursorConversationId":"conv-123"}`),
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: json.RawMessage(`"hello"`),
			},
		},
	}
	model := ResolvedAlias{Alias: "gpt-5.4"}

	out := BuildRequest(req, model, "")
	if out.PromptCache != "cursor:conv-123" {
		t.Fatalf("prompt_cache_key=%q want %q", out.PromptCache, "cursor:conv-123")
	}

	if out.WebsocketSessionKey != "cursor:conv-123" {
		t.Fatalf("websocket session key=%q want %q", out.WebsocketSessionKey, "cursor:conv-123")
	}
}

func TestCodexClientMetadataIncludesInstallationAndWindowIDs(t *testing.T) {
	got := clientMetadataForTest("acct-123", "cursor:conv-123:0")
	if got == nil {
		t.Fatalf("expected populated client metadata")
	}

	if got.InstallationID != "acct-123" {
		t.Fatalf("installation id=%q", got.InstallationID)
	}

	if got.WindowID != "cursor:conv-123:0" {
		t.Fatalf("window id=%q", got.WindowID)
	}

	// The serialized JSON keys must be the codex-cli wire keys.
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}

	var payload map[string]string
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}

	if payload["x-codex-installation-id"] != "acct-123" {
		t.Fatalf("wire installation id=%q", payload["x-codex-installation-id"])
	}

	if payload["x-codex-window-id"] != "cursor:conv-123:0" {
		t.Fatalf("wire window id=%q", payload["x-codex-window-id"])
	}
}

func TestBuildCodexManagedPromptPlanUsesAssistantAnchorForIncrementalPrompt(t *testing.T) {
	plan := buildManagedPromptPlanForTest([]ChatMessage{
		{Role: "system", Content: mustRaw(`"sys"`)},
		{Role: "user", Content: mustRaw(`"first user"`)},
		{Role: "assistant", Content: mustRaw(`"first answer"`)},
		{Role: "user", Content: mustRaw(`"second user"`)},
	})
	if plan.System != "sys" {
		t.Fatalf("System=%q", plan.System)
	}

	if !strings.Contains(plan.FullPrompt, "assistant: first answer") {
		t.Fatalf("FullPrompt=%q", plan.FullPrompt)
	}

	if plan.IncrementalPrompt != "user: second user" {
		t.Fatalf("IncrementalPrompt=%q", plan.IncrementalPrompt)
	}

	if plan.AssistantAnchor != "first answer" {
		t.Fatalf("AssistantAnchor=%q", plan.AssistantAnchor)
	}
}

func TestBuildCodexManagedPromptPlanStripsThinkingEnvelopeFromAssistantAnchor(t *testing.T) {
	assistant := mustRaw(
		`"<!--clyde-thinking-->\n> **💭 Thinking...**\n> \n\n<!--/clyde-thinking-->\n\nFinal answer.\n"`,
	)
	plan := buildManagedPromptPlanForTest([]ChatMessage{
		{Role: "user", Content: mustRaw(`"question"`)},
		{Role: "assistant", Content: assistant},
		{Role: "user", Content: mustRaw(`"follow up"`)},
	})
	if plan.AssistantAnchor != "Final answer." {
		t.Fatalf("AssistantAnchor=%q want %q", plan.AssistantAnchor, "Final answer.")
	}
}

func TestDeriveCodexCacheCreationTokens(t *testing.T) {
	if got := deriveCacheCreationTokensForTest(0, 4096); got != 4096 {
		t.Fatalf("DeriveCacheCreationTokens first turn=%d want 4096", got)
	}

	if got := deriveCacheCreationTokensForTest(4096, 6144); got != 2048 {
		t.Fatalf("DeriveCacheCreationTokens growth=%d want 2048", got)
	}

	if got := deriveCacheCreationTokensForTest(6144, 2048); got != 0 {
		t.Fatalf("DeriveCacheCreationTokens shrink=%d want 0", got)
	}
}

func TestParseCodexSSERetainsReasoningSignalWithoutVisibleText(t *testing.T) {
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.output_text.delta",
				`data: {"delta":"Answer."}`,
				"",
				"event: response.completed",
				`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":7}}},"sequence_number":10}`,
				"",
			},
			"\n",
		) + "\n",
	)
	got, res, err := collectCodexSSEForTest(stream)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	if !res.ReasoningSignaled {
		t.Fatalf("expected reasoning signal")
	}

	if !res.ReasoningVisible {
		t.Fatalf("expected synthetic visible reasoning marker")
	}

	if !strings.Contains(got, "Answer.") {
		t.Fatalf("missing streamed answer: %q", got)
	}

	if !strings.Contains(got, `<!--clyde-thinking data-origin="codex"-->`) ||
		!strings.Contains(got, "<!--/clyde-thinking-->") {
		t.Fatalf("missing synthetic thinking envelope: %q", got)
	}
}

func TestParseCodexSSEEmitsToolCallDeltas(t *testing.T) {
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.output_item.added",
				`data: {"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":""}}`,
				"",
				"event: response.function_call_arguments.delta",
				`data: {"item_id":"fc_1","delta":"{\"path\":\"out.md\"}"}`,
				"",
				"event: response.completed",
				`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}},"sequence_number":10}`,
				"",
			},
			"\n",
		) + "\n",
	)
	got, res, err := parseCodexSSEChunksForTest(stream)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	if res.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason=%q want tool_calls", res.FinishReason)
	}

	var deltas []adapteropenai.ToolCall

	for _, ch := range got {
		if len(ch.Choices) == 0 {
			continue
		}

		deltas = append(deltas, ch.Choices[0].Delta.ToolCalls...)
	}

	if len(deltas) < 2 {
		t.Fatalf("tool delta len=%d want >=2", len(deltas))
	}

	if deltas[0].Function.Name != "read_file" {
		t.Fatalf("first tool name=%q want read_file", deltas[0].Function.Name)
	}

	if deltas[1].Function.Arguments != `{"path":"out.md"}` {
		t.Fatalf("second args=%q", deltas[1].Function.Arguments)
	}
}

func TestParseCodexSSEEmitsToolArgumentsFromDoneWhenNoDeltaArrives(t *testing.T) {
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.output_item.added",
				`data: {"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":""}}`,
				"",
				"event: response.output_item.done",
				`data: {"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"out.md\"}"}}`,
				"",
				"event: response.completed",
				`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}},"sequence_number":10}`,
				"",
			},
			"\n",
		) + "\n",
	)
	got, res, err := parseCodexSSEChunksForTest(stream)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	if res.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason=%q want tool_calls", res.FinishReason)
	}

	calls := collectToolCalls(got)
	if len(calls) != 2 {
		t.Fatalf("tool call chunks=%d want 2: %#v", len(calls), calls)
	}

	if calls[0].Function.Name != "read_file" {
		t.Fatalf("tool name=%q want read_file", calls[0].Function.Name)
	}

	if calls[1].Function.Arguments != `{"path":"out.md"}` {
		t.Fatalf("args=%q want full JSON", calls[1].Function.Arguments)
	}
}

func TestParseCodexSSEDoesNotDuplicateToolArgumentsOnDoneAfterDelta(t *testing.T) {
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.output_item.added",
				`data: {"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"write_file","arguments":""}}`,
				"",
				"event: response.function_call_arguments.delta",
				`data: {"item_id":"fc_1","delta":"{\"path\":\"out.md\"}"}`,
				"",
				"event: response.output_item.done",
				`data: {"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"write_file","arguments":"{\"path\":\"out.md\"}"}}`,
				"",
				"event: response.completed",
				`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}},"sequence_number":10}`,
				"",
			},
			"\n",
		) + "\n",
	)
	got, _, err := parseCodexSSEChunksForTest(stream)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	var args []string

	for _, ch := range got {
		if len(ch.Choices) == 0 {
			continue
		}

		for _, tc := range ch.Choices[0].Delta.ToolCalls {
			if tc.Function.Arguments != "" {
				args = append(args, tc.Function.Arguments)
			}
		}
	}

	if len(args) != 1 {
		t.Fatalf("argument delta count=%d want 1 (%v)", len(args), args)
	}

	if args[0] != `{"path":"out.md"}` {
		t.Fatalf("args=%q want single full JSON", args[0])
	}
}

func TestParseCodexSSEEmitsToolIdentityOnlyOnce(t *testing.T) {
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.output_item.added",
				`data: {"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":""}}`,
				"",
				"event: response.function_call_arguments.delta",
				`data: {"item_id":"fc_1","delta":"{\"path\":\"go.mod\"}"}`,
				"",
				"event: response.completed",
				`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}},"sequence_number":10}`,
				"",
			},
			"\n",
		) + "\n",
	)
	got, _, err := parseCodexSSEChunksForTest(stream)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	calls := collectToolCalls(got)
	if len(calls) != 2 {
		t.Fatalf("tool call chunks=%d want 2: %#v", len(calls), calls)
	}

	if calls[0].ID != "call_1" || calls[0].Type != "function" ||
		calls[0].Function.Name != "read_file" {
		t.Fatalf("identity chunk=%#v", calls[0])
	}

	if calls[1].ID != "" || calls[1].Type != "" || calls[1].Function.Name != "" {
		t.Fatalf("argument chunk repeated identity: %#v", calls[1])
	}

	if calls[1].Function.Arguments != `{"path":"go.mod"}` {
		t.Fatalf("argument chunk args=%q", calls[1].Function.Arguments)
	}
}

func TestParseCodexSSEPassesThroughToolNames(t *testing.T) {
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.output_item.added",
				`data: {"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":""}}`,
				"",
				"event: response.function_call_arguments.delta",
				`data: {"item_id":"fc_1","delta":"{\"path\":\"out.md\"}"}`,
				"",
				"event: response.completed",
				`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}},"sequence_number":10}`,
				"",
			},
			"\n",
		) + "\n",
	)
	got, _, err := parseCodexSSEChunksForTest(stream)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	var names []string

	for _, ch := range got {
		if len(ch.Choices) == 0 {
			continue
		}

		for _, tc := range ch.Choices[0].Delta.ToolCalls {
			if tc.Function.Name != "" {
				names = append(names, tc.Function.Name)
			}
		}
	}

	if len(names) != 1 || names[0] != "read_file" {
		t.Fatalf("tool names=%v want [read_file]", names)
	}
}

func TestParseCodexSSEMapsNativeLocalShellToDeclaredCommandTool(t *testing.T) {
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.output_item.done",
				`data: {"item":{"id":"ls_1","type":"local_shell_call","call_id":"call_shell","status":"completed","action":{"type":"exec","command":["zsh","-lc","pwd"],"working_directory":"/repo","timeout_ms":1000}}}`,
				"",
				"event: response.completed",
				`data: {"response":{"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}}`,
				"",
			},
			"\n",
		) + "\n",
	)
	// Declared command tool "Shell"; codex answered with a native
	// local_shell_call. The call maps back to the declared name by shape.
	declared := []codexwire.ToolSpec{declaredCommandToolSpec("Shell")}
	got, res, err := parseCodexSSEChunksForTestWithTools(stream, declared)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	if res.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason=%q", res.FinishReason)
	}

	calls := collectToolCalls(got)
	if len(calls) != 2 {
		t.Fatalf("tool call chunks=%d want 2: %#v", len(calls), calls)
	}

	if calls[0].Function.Name != "Shell" {
		t.Fatalf("tool name=%q want Shell (the declared command tool)", calls[0].Function.Name)
	}

	var args map[string]any
	if err := json.Unmarshal([]byte(calls[1].Function.Arguments), &args); err != nil {
		t.Fatalf("args JSON: %v", err)
	}

	if args["command"] != "pwd" || args["workdir"] != "/repo" ||
		args["timeout_ms"].(float64) != 1000 {
		t.Fatalf("args=%v", args)
	}
}

func TestParseCodexSSEPassesShellCommandFunctionCallThrough(t *testing.T) {
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.output_item.added",
				`data: {"item":{"id":"fc_1","type":"function_call","call_id":"call_shell","name":"shell_command","arguments":""}}`,
				"",
				"event: response.function_call_arguments.delta",
				`data: {"item_id":"fc_1","delta":"{\"command\":\"pwd\","}`,
				"",
				"event: response.function_call_arguments.delta",
				`data: {"item_id":"fc_1","delta":"\"workdir\":\"/repo\",\"timeout_ms\":1000}"}`,
				"",
				"event: response.output_item.done",
				`data: {"item":{"id":"fc_1","type":"function_call","call_id":"call_shell","name":"shell_command","arguments":""}}`,
				"",
				"event: response.completed",
				`data: {"response":{"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}}`,
				"",
			},
			"\n",
		) + "\n",
	)
	got, res, err := parseCodexSSEChunksForTest(stream)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	if res.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason=%q", res.FinishReason)
	}

	calls := collectToolCalls(got)
	// shell_command is a plain function_call: its name and JSON arguments
	// pass through verbatim with no field reshaping, so the streamed
	// argument deltas arrive unmodified.
	if calls[0].Function.Name != "shell_command" {
		t.Fatalf("tool name=%q want shell_command", calls[0].Function.Name)
	}

	var joined strings.Builder

	for _, c := range calls[1:] {
		joined.WriteString(c.Function.Arguments)
	}

	var args map[string]any
	if err := json.Unmarshal([]byte(joined.String()), &args); err != nil {
		t.Fatalf("args JSON: %v from %q", err, joined.String())
	}

	if args["command"] != "pwd" || args["workdir"] != "/repo" ||
		args["timeout_ms"].(float64) != 1000 {
		t.Fatalf("args=%v want verbatim codex shell_command fields", args)
	}
}

func TestParseCodexSSEMapsNativeApplyPatchToDeclaredPatchTool(t *testing.T) {
	patch := "*** Begin Patch\n*** Add File: out.md\n+ok\n*** End Patch\n"
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.output_item.added",
				`data: {"item":{"id":"ct_1","type":"custom_tool_call","call_id":"call_patch","name":"apply_patch","input":""}}`,
				"",
				"event: response.custom_tool_call_input.delta",
				`data: {"item_id":"ct_1","call_id":"call_patch","delta":"*** Begin Patch\n"}`,
				"",
				"event: response.custom_tool_call_input.delta",
				`data: {"item_id":"ct_1","call_id":"call_patch","delta":"*** Add File: out.md\n+ok\n*** End Patch\n"}`,
				"",
				"event: response.output_item.done",
				`data: {"item":{"id":"ct_1","type":"custom_tool_call","call_id":"call_patch","name":"apply_patch","input":""}}`,
				"",
				"event: response.completed",
				`data: {"response":{"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}}`,
				"",
			},
			"\n",
		) + "\n",
	)
	// Declared patch tool "ApplyPatch"; codex answered with a native
	// freeform apply_patch custom_tool_call. The call maps back to the
	// declared name by shape and the patch body arrives intact.
	declared := []codexwire.ToolSpec{declaredPatchToolSpec("ApplyPatch")}
	got, res, err := parseCodexSSEChunksForTestWithTools(stream, declared)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	if res.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason=%q", res.FinishReason)
	}

	calls := collectToolCalls(got)
	if len(calls) != 3 {
		t.Fatalf("tool call chunks=%d want 3: %#v", len(calls), calls)
	}

	if calls[0].Function.Name != "ApplyPatch" {
		t.Fatalf("tool name=%q want ApplyPatch (the declared patch tool)", calls[0].Function.Name)
	}

	if gotPatch := calls[1].Function.Arguments + calls[2].Function.Arguments; gotPatch != patch {
		t.Fatalf("patch args=%q want %q", gotPatch, patch)
	}
}

func TestParseCodexSSESeparatesSummaryFromReasoningBody(t *testing.T) {
	stream := strings.NewReader(
		strings.Join(
			[]string{
				"event: response.reasoning_summary_text.delta",
				`data: {"delta":"Exploring pet-color constraints"}`,
				"",
				"event: response.reasoning_text.delta",
				`data: {"delta":"I am checking combinations."}`,
				"",
				"event: response.output_text.delta",
				`data: {"delta":"Final answer."}`,
				"",
				"event: response.completed",
				`data: {"response":{"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":7}}}}`,
				"",
			},
			"\n",
		) + "\n",
	)
	got, _, err := collectCodexSSEForTest(stream)
	if err != nil {
		t.Fatalf("ParseSSE: %v", err)
	}

	out := got
	if !strings.Contains(
		out,
		"Exploring pet-color constraints\n> \n> I am checking combinations.",
	) {
		t.Fatalf("expected blank-line-separated reasoning sections, got %q", out)
	}

	if !strings.Contains(out, "Final answer.") {
		t.Fatalf("missing final answer: %q", out)
	}
}

func TestCodexRendererSeparatesSummarySections(t *testing.T) {
	r := adapterrender.NewEventRenderer("req", "alias", "codex", nil)
	firstSummaryIndex := 0
	secondSummaryIndex := 1
	firstChunks := r.HandleEvent(adapterrender.ReasoningDelta{
		Text:          "First heading",
		ReasoningKind: "summary",
		SummaryIndex:  &firstSummaryIndex,
		Signature:     "",
		RedactedData:  "",
		ItemID:        "",
		ItemType:      "",
	})
	secondChunks := r.HandleEvent(adapterrender.ReasoningDelta{
		Text:          "Second heading",
		ReasoningKind: "summary",
		SummaryIndex:  &secondSummaryIndex,
		Signature:     "",
		RedactedData:  "",
		ItemID:        "",
		ItemType:      "",
	})
	first := firstChunks[0].Choices[0].Delta.Content
	second := secondChunks[0].Choices[0].Delta.Content
	if !strings.Contains(first, `<!--clyde-thinking data-origin="codex"-->`) {
		t.Fatalf("missing opening envelope: %q", first)
	}

	if !strings.Contains(second, "\n> \n> Second heading") {
		t.Fatalf("expected summary separation, got %q", second)
	}
}

func TestCodexRendererSeparatesBoldSummaryHeadingWithoutIndexChange(t *testing.T) {
	r := adapterrender.NewEventRenderer("req", "alias", "codex", nil)
	_ = r.HandleEvent(adapterrender.ReasoningDelta{
		Text:          "First paragraph.",
		ReasoningKind: "summary",
		SummaryIndex:  nil,
		Signature:     "",
		RedactedData:  "",
		ItemID:        "",
		ItemType:      "",
	})
	secondChunks := r.HandleEvent(adapterrender.ReasoningDelta{
		Text:          "**Second heading**",
		ReasoningKind: "summary",
		SummaryIndex:  nil,
		Signature:     "",
		RedactedData:  "",
		ItemID:        "",
		ItemType:      "",
	})
	second := secondChunks[0].Choices[0].Delta.Content
	if !strings.Contains(second, "\n> \n> **Second heading**") {
		t.Fatalf("expected bold heading separation, got %q", second)
	}
}

func TestCodexRendererOpensThinkingWithoutPlaceholderBody(t *testing.T) {
	r := adapterrender.NewEventRenderer("req", "alias", "codex", nil)
	chunks := r.HandleEvent(adapterrender.ReasoningSignaled{
		ReasoningKind: "",
		ItemID:        "",
		ItemType:      "",
	})
	if len(chunks) != 1 {
		t.Fatalf("chunks=%d want 1", len(chunks))
	}

	got := chunks[0].Choices[0].Delta.Content
	if !strings.Contains(got, `<!--clyde-thinking data-origin="codex"-->`) ||
		strings.Contains(got, "\n> Thinking...") {
		t.Fatalf("unexpected thinking marker: %q", got)
	}

	if chunks := r.HandleEvent(adapterrender.ReasoningFinished{
		ReasoningKind:    "",
		EncryptedContent: "",
		Signature:        "",
		ItemID:           "",
		ItemType:         "",
	}); len(chunks) != 1 {
		t.Fatalf("finish chunks=%d want close marker", len(chunks))
	} else if close := chunks[0].Choices[0].Delta.Content; !strings.Contains(
		close,
		"<!--/clyde-thinking-->",
	) {
		t.Fatalf("missing close marker: %q", close)
	}
}

func collectCodexSSEForTest(stream *strings.Reader) (string, RunResult, error) {
	renderer := adapterrender.NewEventRenderer("req", "alias", "codex", nil)
	var got strings.Builder
	res, err := ParseSSEEventsWithOptions(
		context.Background(),
		stream,
		func(ev adapterrender.Event) error {
			for _, ch := range renderer.HandleEvent(ev) {
				if len(ch.Choices) > 0 {
					got.WriteString(ch.Choices[0].Delta.Content)
				}
			}

			return nil
		},
		sseInstrumentationContext{},
		SSEParseOptions{DropEncryptedContent: false},
	)

	return got.String(), res, err
}

func parseCodexSSEChunksForTest(
	stream *strings.Reader,
) ([]adapteropenai.StreamChunk, RunResult, error) {
	return parseCodexSSEChunksForTestWithTools(stream, nil)
}

func parseCodexSSEChunksForTestWithTools(
	stream *strings.Reader,
	declaredTools []codexwire.ToolSpec,
) ([]adapteropenai.StreamChunk, RunResult, error) {
	renderer := adapterrender.NewEventRenderer("req", "alias", "codex", nil)
	var got []adapteropenai.StreamChunk
	res, err := ParseSSEEventsWithOptions(
		context.Background(),
		stream,
		func(ev adapterrender.Event) error {
			got = append(got, renderer.HandleEvent(ev)...)
			return nil
		},
		sseInstrumentationContext{},
		SSEParseOptions{DropEncryptedContent: false, DeclaredTools: declaredTools},
	)

	return got, res, err
}

func collectToolCalls(chunks []adapteropenai.StreamChunk) []adapteropenai.ToolCall {
	var out []adapteropenai.ToolCall

	for _, ch := range chunks {
		if len(ch.Choices) == 0 {
			continue
		}

		out = append(out, ch.Choices[0].Delta.ToolCalls...)
	}

	return out
}

func codexInputContentType(item codexwire.InputItem) codexwire.ContentItemType {
	if len(item.Content) == 0 {
		return ""
	}

	return item.Content[0].Type
}

func codexInputContentText(item codexwire.InputItem) string {
	if len(item.Content) == 0 {
		return ""
	}

	return item.Content[0].Text
}

func codexInputContentParts(item codexwire.InputItem) codexwire.ContentItems {
	return item.Content
}

func codexItemTypeString(item codexwire.InputItem) codexwire.ItemType {
	return item.Type
}

func TestBuildCodexRequestParityMatrixPreservesAliasIntent(t *testing.T) {
	cases := []struct {
		name        string
		model       ResolvedAlias
		metadata    []byte
		serviceTier string
		text        []byte
		// Non-codex-cli budget hints supplied on the inbound request. They
		// must never reach the codex wire body.
		maxCompletion        *int
		truncation           string
		promptCacheRetention string
		wantModel            string
		wantTier             string
	}{
		{
			name:      "native_alias_preserves_upstream_model",
			model:     ResolvedAlias{Alias: "gpt-5.4", WireModel: "gpt-5.4"},
			wantModel: "gpt-5.4",
		},
		{
			name:      "native_long_context_alias_preserves_upstream_model",
			model:     ResolvedAlias{Alias: "gpt-5.4", WireModel: "gpt-5.4"},
			wantModel: "gpt-5.4",
		},
		{
			name: "spark_alias_preserves_spark_slug",
			model: ResolvedAlias{
				Alias:     "gpt-5.3-codex-spark",
				WireModel: "gpt-5.3-codex-spark",
			},
			wantModel: "gpt-5.3-codex-spark",
		},
		{
			name:      "service_tier_passthrough_drops_max_completion",
			model:     ResolvedAlias{Alias: "gpt-5.4", WireModel: "gpt-5.4"},
			metadata:  mustRaw(`{"service_tier":"fast"}`),
			wantModel: "gpt-5.4",
			wantTier:  "priority",
			maxCompletion: func() *int {
				v := 4096
				return &v
			}(),
		},
		{
			name:                 "text_passthrough_drops_truncation_and_retention",
			model:                ResolvedAlias{Alias: "gpt-5.4", WireModel: "gpt-5.4"},
			wantModel:            "gpt-5.4",
			wantTier:             "priority",
			serviceTier:          "fast",
			text:                 mustRaw(`{"verbosity":"high"}`),
			truncation:           "auto",
			promptCacheRetention: "24h",
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				req := ChatRequest{
					Metadata:             tc.metadata,
					MaxComplTokens:       tc.maxCompletion,
					ServiceTier:          tc.serviceTier,
					Text:                 tc.text,
					Truncation:           tc.truncation,
					PromptCacheRetention: tc.promptCacheRetention,
					Messages: []ChatMessage{
						{
							Role:    "user",
							Content: json.RawMessage(`"hello"`),
						},
					},
				}
				out := BuildRequest(req, tc.model, "")
				if out.Model != tc.wantModel {
					t.Fatalf("model=%q want %q", out.Model, tc.wantModel)
				}

				if tc.wantTier != "" && out.ServiceTier != tc.wantTier {
					t.Fatalf("service_tier=%q want %q", out.ServiceTier, tc.wantTier)
				}

				if len(tc.text) > 0 && string(out.Text) != string(tc.text) {
					t.Fatalf("text=%s want %s", out.Text, tc.text)
				}

				encoded, err := json.Marshal(out)
				if err != nil {
					t.Fatalf("marshal request: %v", err)
				}

				var payload map[string]any
				if err := json.Unmarshal(encoded, &payload); err != nil {
					t.Fatalf("unmarshal payload: %v", err)
				}

				for _, field := range []string{
					"max_completion_tokens",
					"truncation",
					"prompt_cache_retention",
				} {
					if _, present := payload[field]; present {
						t.Fatalf(
							"codex-cli-foreign field %q leaked into body: %v",
							field,
							payload[field],
						)
					}
				}
			},
		)
	}
}
