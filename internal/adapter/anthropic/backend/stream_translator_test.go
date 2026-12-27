package anthropicbackend

import (
	"context"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/anthropic"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
)

// TestStreamTranslatorRedactedThinkingFlowsThroughHandleEvents asserts that
// a captured Anthropic SSE sequence containing surrounding text_delta
// events plus a redacted_thinking content_block_start (with the opaque
// data blob inline) followed by content_block_stop flows through
// HandleEventEvents without error and emits the expected reasoning
// triplet: EventReasoningSignaled with ReasoningKind="redacted",
// EventReasoningDelta with ReasoningKind="redacted" carrying the data
// blob on RedactedData, and EventReasoningFinished. The text_delta
// events bracketing the redacted span are emitted as
// EventAssistantTextDelta so the redacted span does not interfere with
// the surrounding visible-text flow.
func TestStreamTranslatorRedactedThinkingFlowsThroughHandleEvents(t *testing.T) {
	t.Parallel()
	tr := NewStreamTranslator(context.Background(), "req-redacted", "alias-redacted")

	type step struct {
		name    string
		payload string
	}
	sequence := []step{
		{
			name:    "message_start",
			payload: `{"type":"message_start","message":{"usage":{"input_tokens":1,"output_tokens":0}}}`,
		},
		{
			name:    "content_block_start",
			payload: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		},
		{
			name:    "content_block_delta",
			payload: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"prefix "}}`,
		},
		{name: "content_block_stop", payload: `{"type":"content_block_stop","index":0}`},
		{
			name:    "content_block_start",
			payload: `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"REDACTED_BLOB_BASE64=="}}`,
		},
		{name: "content_block_stop", payload: `{"type":"content_block_stop","index":1}`},
		{
			name:    "content_block_start",
			payload: `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
		},
		{
			name:    "content_block_delta",
			payload: `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"suffix"}}`,
		},
		{name: "content_block_stop", payload: `{"type":"content_block_stop","index":2}`},
	}

	var emitted []adapterrender.Event

	for _, s := range sequence {
		events, _, _, _, err := tr.HandleEventEvents(s.name, []byte(s.payload))
		if err != nil {
			t.Fatalf("HandleEventEvents(%s): %v", s.name, err)
		}

		emitted = append(emitted, events...)
	}

	var (
		sawSignaled bool
		sawDelta    bool
		sawFinished bool
		sawPrefix   bool
		sawSuffix   bool
		dataBlob    string
	)

	for _, ev := range emitted {
		switch e := ev.(type) {
		case adapterrender.ReasoningSignaled:
			if strings.TrimSpace(e.ReasoningKind) == "redacted" {
				sawSignaled = true
			}
		case adapterrender.ReasoningDelta:
			if strings.TrimSpace(e.ReasoningKind) == "redacted" {
				sawDelta = true
				dataBlob = e.RedactedData
				if strings.TrimSpace(e.Text) != "[redacted]" {
					t.Fatalf("redacted delta text=%q want [redacted]", e.Text)
				}
			}
		case adapterrender.ReasoningFinished:
			if strings.TrimSpace(e.ReasoningKind) == "redacted" {
				sawFinished = true
			}
		case adapterrender.TextDelta:
			if e.Text == "prefix " {
				sawPrefix = true
			}

			if e.Text == "suffix" {
				sawSuffix = true
			}
		}
	}

	if !sawSignaled {
		t.Fatalf("missing EventReasoningSignaled with ReasoningKind=redacted in %+v", emitted)
	}

	if !sawDelta {
		t.Fatalf("missing EventReasoningDelta with ReasoningKind=redacted in %+v", emitted)
	}

	if !sawFinished {
		t.Fatalf("missing EventReasoningFinished with ReasoningKind=redacted in %+v", emitted)
	}

	if dataBlob != "REDACTED_BLOB_BASE64==" {
		t.Fatalf("RedactedData=%q want REDACTED_BLOB_BASE64==", dataBlob)
	}

	if !sawPrefix || !sawSuffix {
		t.Fatalf("expected surrounding text deltas to flow through; got %+v", emitted)
	}
}

func TestStreamTranslatorCapturesUpstreamResponseID(t *testing.T) {
	t.Parallel()

	tr := NewStreamTranslator(context.Background(), "req-id-test", "alias-id-test")
	payload := `{"type":"message_start","message":{"id":"msg_01XYZ","usage":{"input_tokens":7,"output_tokens":0}}}`
	if _, _, _, _, err := tr.HandleEventEvents("message_start", []byte(payload)); err != nil {
		t.Fatalf("HandleEventEvents(message_start): %v", err)
	}

	if got := tr.UpstreamResponseID(); got != "msg_01XYZ" {
		t.Fatalf("UpstreamResponseID() = %q, want %q", got, "msg_01XYZ")
	}
}

func TestRunStreamAndCollectExecutionPropagateUpstreamResponseID(t *testing.T) {
	t.Parallel()

	streamFn := func(
		_ context.Context,
		_ anthropic.Request,
		sink anthropic.EventSink,
	) (anthropic.Usage, string, error) {
		if err := sink(anthropic.StreamMessageStart{MessageID: "msg_01PROPAGATE"}); err != nil {
			return anthropic.Usage{}, "", err
		}

		if err := sink(anthropic.StreamTextDelta{
			BlockIndex: 0,
			Text:       "ok",
		}); err != nil {
			return anthropic.Usage{}, "", err
		}

		if err := sink(anthropic.StreamStop{StopReason: "end_turn"}); err != nil {
			return anthropic.Usage{}, "", err
		}

		return anthropic.Usage{InputTokens: 3, OutputTokens: 2}, "end_turn", nil
	}

	rtStream := &fakeResponseDispatcher{streamEvents: streamFn}
	streamRes, err := RunStreamExecution(
		rtStream,
		context.Background(),
		anthropic.Request{Model: "claude-sonnet-4-6"},
		nil,
		"req-stream-id",
		time.Now(),
		"tracker-stream",
		rtStream.WriteEvent,
	)
	if err != nil {
		t.Fatalf("RunStreamExecution: %v", err)
	}

	if streamRes.UpstreamResponseID != "msg_01PROPAGATE" {
		t.Fatalf(
			"stream UpstreamResponseID = %q, want %q",
			streamRes.UpstreamResponseID,
			"msg_01PROPAGATE",
		)
	}

	rtCollect := &fakeResponseDispatcher{streamEvents: streamFn}
	collectRes, err := RunCollectExecution(
		rtCollect,
		context.Background(),
		anthropic.Request{Model: "claude-sonnet-4-6"},
		nil,
		"req-collect-id",
		time.Now(),
		"tracker-collect",
		rtCollect.WriteEvent,
		rtCollect.FlushEventWriter,
		func() []adapterrender.Event { return rtCollect.events },
	)
	if err != nil {
		t.Fatalf("RunCollectExecution: %v", err)
	}

	if collectRes.UpstreamResponseID != "msg_01PROPAGATE" {
		t.Fatalf(
			"collect UpstreamResponseID = %q, want %q",
			collectRes.UpstreamResponseID,
			"msg_01PROPAGATE",
		)
	}
}
