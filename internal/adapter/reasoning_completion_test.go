package adapter

import (
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/content"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
)

func TestResponsesLateReplayMetadata(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		include bool
		sig     string
	}{
		{"requested", true, "signed"},
		{"not requested", false, "signed"},
		{"missing", true, ""},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				recorder := httptest.NewRecorder()
				writer, err := newResponsesStreamWriter(
					recorder,
					"resp_late",
					"model",
					nil,
					slog.Default(),
				)
				if err != nil {
					t.Fatal(err)
				}

				writer.includeEncryptedReasoning = test.include
				write := func(event render.Event) {
					t.Helper()
					if err := writer.WriteEvent(event); err != nil {
						t.Fatal(err)
					}
				}

				write(render.ReasoningDelta{Text: "checking"})
				write(render.TextDelta{Text: "first"})
				if !strings.Contains(recorder.Body.String(), "response.output_text.delta") {
					t.Fatal("text did not stream while waiting for replay metadata")
				}

				if test.sig != "" {
					write(render.ReplayMetadata{
						Part: render.SyntheticPart{
							Kind:      render.SyntheticThoughtSignature,
							Origin:    "fixture",
							Signature: test.sig,
						},
					})
				}

				write(render.TextDelta{Text: " second"})

				if err := writer.finish(provider.Result{FinishReason: "stop"}); err != nil {
					t.Fatal(err)
				}

				frames := parseResponsesStreamFrames(t, recorder.Body.String())
				terminal := frames[len(frames)-1].Response
				if terminal == nil || len(terminal.Output) != 2 {
					t.Fatalf("terminal response = %#v", terminal)
				}

				var done []responsesStreamFrame

				for _, frame := range frames {
					if frame.Name == openai.ResponsesEventOutputItemDone {
						done = append(done, frame)
					}
				}

				if len(done) != 2 || done[0].OutputIndex != 0 || done[0].Item == nil ||
					done[0].Item.Type != "reasoning" || done[1].OutputIndex != 1 ||
					done[1].Item == nil || done[1].Item.Type != "message" {
					t.Fatalf("unexpected completed items: %#v", done)
				}

				item := done[0].Item
				want := ""
				if test.include {
					want = content.EncodeEncryptedReplay("fixture", test.sig)
				}

				final := terminal.Output[0]
				if item.EncryptedContent != want || final.EncryptedContent != want ||
					item.ID != final.ID || len(item.Summary) != 1 ||
					item.Summary[0].Text != "checking" {
					t.Fatalf("completed reasoning differs from requested replay: %#v", item)
				}
			},
		)
	}
}

func TestResponsesSeparateLateReplaySignatures(t *testing.T) {
	t.Parallel()

	recorder := httptest.NewRecorder()
	writer, err := newResponsesStreamWriter(recorder, "resp_segments", "model", nil, slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	writer.includeEncryptedReasoning = true

	for _, segment := range []string{"first", "second"} {
		for _, event := range []render.Event{
			render.ReasoningDelta{Text: segment},
			render.TextDelta{Text: "answer"},
			render.ReplayMetadata{
				Part: render.SyntheticPart{
					Kind:      render.SyntheticThoughtSignature,
					Origin:    "fixture",
					Signature: segment,
				},
			},
		} {
			if err := writer.WriteEvent(event); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := writer.finish(provider.Result{FinishReason: "stop"}); err != nil {
		t.Fatal(err)
	}

	completed := 0

	for _, frame := range parseResponsesStreamFrames(t, recorder.Body.String()) {
		if frame.Name != openai.ResponsesEventOutputItemDone || frame.Item.Type != "reasoning" {
			continue
		}

		if len(frame.Item.Summary) != 1 ||
			frame.Item.EncryptedContent != content.EncodeEncryptedReplay(
				"fixture",
				frame.Item.Summary[0].Text,
			) {
			t.Fatalf("mismatched replay signature at output index %d", frame.OutputIndex)
		}

		completed++
	}

	if completed != 2 {
		t.Fatalf("completed %d reasoning segments, want 2", completed)
	}
}
