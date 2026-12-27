package antigravity

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestKeepAliveRequest(t *testing.T) {
	original, err := NewCodeAssistEnvelope(
		GenerateContentRequest{
			Contents:         []content{{Role: roleUser, Parts: []part{textPart("question")}}},
			GenerationConfig: generationConfig{MaxOutputTokens: new(512)},
		},
		EnvelopeMetadata{
			Model:          "model",
			Project:        "project",
			ConversationID: "chat",
			SessionID:      "session",
			UUID:           "trajectory",
			Step:           1,
			Turn:           4,
			UnixMillis:     1000,
			Labels:         &CodeAssistLabels{},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	ping := keepAliveRequest(original, 2)
	if ping.RequestID == original.RequestID || !strings.HasPrefix(ping.RequestID, "agent/chat/") ||
		!strings.HasSuffix(ping.RequestID, "/trajectory/1") {
		t.Fatalf("unexpected ping request ID %q", ping.RequestID)
	}

	want := *original.Request.Labels
	want.RequestID = "trajectory-4-keepalive-2"
	want.PromptCacheKeepAlive = "true"
	if ping.Request.Labels == nil || *ping.Request.Labels != want ||
		ping.Request.SessionID != "session" {
		t.Fatalf("unexpected ping identity %+v", ping.Request)
	}

	if *ping.Request.GenerationConfig.MaxOutputTokens != 1 ||
		*original.Request.GenerationConfig.MaxOutputTokens != 512 {
		t.Fatal("only the ping should request one token")
	}

	if original.Request.Labels.RequestID != "trajectory-4" ||
		original.Request.Labels.PromptCacheKeepAlive != "" {
		t.Fatal("the ping changed the original labels")
	}

	original.Request.Labels = nil
	ping = keepAliveRequest(original, 1)
	if ping.Request.Labels.RequestID != "session-keepalive-1" ||
		ping.Request.Labels.TrajectoryID != "" {
		t.Fatalf("unexpected ping labels for a chat without a trajectory %+v", ping.Request.Labels)
	}
}

func TestKeepAliveRequestContents(t *testing.T) {
	user := func(parts ...part) content { return content{Role: roleUser, Parts: parts} }
	model := func(parts ...part) content { return content{Role: roleModel, Parts: parts} }
	question := user(textPart("question"))
	answer := content{Role: roleModel, Parts: []part{textPart("answer")}}
	period := user(textPart("."))
	image := inlineDataPart(&inlineData{
		MIMEType: "image/png",
		Data:     "AQ==",
	})
	other := inlineDataPart(&inlineData{
		MIMEType: "image/png",
		Data:     "Ag==",
	})
	toolResult := func(output string) part {
		return functionResponsePart(&functionResponse{
			Name:     "lookup",
			ID:       "call-1",
			Response: functionOutput{Output: output},
		})
	}

	for _, tc := range []struct {
		name        string
		input, want []content
	}{
		{"text", []content{question, answer, question}, []content{question, answer, period}},
		{"empty user", []content{question, user()}, []content{period, user()}},
		{"model", []content{question, answer}, []content{question, answer}},
		{"one image", []content{user(image)}, []content{period}},
		{"empty text and image", []content{user(textPart(""), image)}, []content{period}},
		{"multiple images", []content{user(image, other)}, []content{user(image), period}},
		{
			"text and image",
			[]content{user(textPart("question"), image)},
			[]content{question, period},
		},
		{
			"parallel results",
			[]content{user(toolResult("first"), image, toolResult("second"), other)},
			[]content{user(toolResult("first"), image, toolResult(""))},
		},
		{
			"tool result and image",
			[]content{user(toolResult("found"), image)},
			[]content{user(toolResult(""))},
		},
		{
			"model parallel results",
			[]content{model(toolResult("first"), image, toolResult("second"), other)},
			[]content{model(toolResult("first"), image, toolResult(""))},
		},
		{
			"model tool result and image",
			[]content{question, answer, model(toolResult("found"), image)},
			[]content{question, answer, model(toolResult(""))},
		},
		{
			"wrapped user request",
			[]content{user(textPart("<USER_REQUEST>\nquestion\n</USER_REQUEST>"))},
			[]content{period},
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				var original CodeAssistEnvelope
				original.Request.Contents = tc.input
				before, err := json.Marshal(original)
				if err != nil {
					t.Fatal(err)
				}

				ping := keepAliveRequest(original, 1)
				if !reflect.DeepEqual(ping.Request.Contents, tc.want) {
					t.Errorf("ping contents = %+v, want %+v", ping.Request.Contents, tc.want)
				}

				after, err := json.Marshal(original)
				if err != nil {
					t.Fatal(err)
				}

				if !bytes.Equal(before, after) {
					t.Error("the ping changed the original request")
				}
			},
		)
	}
}
