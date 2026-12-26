package antigravity

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"goodkind.io/clyde/internal/adapter/files"
	"goodkind.io/clyde/internal/adapter/render"
)

func TestContinuationAfterMediaOrCitation(t *testing.T) {
	const image = `data: {"response":{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}}]}}]}}` + "\n\n"

	const source = `data: {"response":{"candidates":[{"citationMetadata":{"citations":[{"uri":"https://example.org/source","startIndex":0,"endIndex":5}]}}]}}` + "\n\n"
	for _, tc := range []struct {
		name, frame, kind string
		fresh             bool
	}{
		{"image", image, "file_path", false},
		{"citation", source, "url_citation", false},
		{"image with new checkpoint", image, "file_path", true},
		{"citation with new checkpoint", source, "url_citation", true},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				synctest.Test(
					t,
					func(t *testing.T) {
						checkLateOutput(t, tc.frame, tc.kind, tc.fresh)
					},
				)
			},
		)
	}
}

func checkLateOutput(t *testing.T, frame, kind string, fresh bool) {
	t.Helper()
	const prefix = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"alpha"}]},"continuationToken":"YWJj"}]}}` + "\n\n"
	const checkpoint = `data: {"response":{"candidates":[{"continuationToken":"ZGVm"}]}}` + "\n\n"
	const suffix = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"resumed"}]},"finishReason":"STOP"}]}}` + "\n\n"

	var requests []string
	transport := streamTransport(func(req *http.Request) (*http.Response, error) {
		var envelope CodeAssistEnvelope
		if err := json.NewDecoder(req.Body).Decode(&envelope); err != nil {
			return nil, err
		}

		requests = append(requests, envelope.Request.ContinuationToken)
		var body io.Reader
		if len(requests) == 1 {
			data := prefix + frame
			if fresh {
				data += checkpoint
			}

			body = io.MultiReader(strings.NewReader(data), interruptedGenerationReader{})
		} else if envelope.Request.ContinuationToken == "YWJj" {
			body = strings.NewReader(frame + suffix)
		} else {
			body = strings.NewReader(suffix)
		}

		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
	})
	backend := continuationTestBackend(t, transport)
	store := files.Store{Dir: t.TempDir()}
	ctx := files.WithOutputStore(t.Context(), store)
	var request CodeAssistEnvelope
	request.Request.Contents = []content{{Parts: []part{textPart("original")}}}
	initial, err := backend.prepareGeneration(
		ctx,
		"fixture-token",
		request,
		nil,
		EnvelopeMetadata{},
	)
	if err != nil {
		t.Fatal(err)
	}

	var events generationEvents
	result, err := backend.executeStream(ctx, initial, &events, nil)
	references, links := 0, 0

	for _, event := range events {
		switch item := event.(type) {
		case render.TextDelta:
			if strings.Contains(item.Text, "/v1/files/") {
				links++
			}
		case render.Reference:
			if item.Annotation.Type == kind {
				references++
			}
		}
	}

	saved, _, listErr := store.List(ctx, files.Query{Limit: 2})
	if listErr != nil {
		t.Fatal(listErr)
	}

	if len(events) < 2 || events[0] != (render.TextDelta{Text: "alpha"}) {
		t.Fatal("expected visible text before the media or citation")
	}

	if fresh {
		if err != nil || len(requests) != 2 || requests[1] != "ZGVm" ||
			result.FinishReason != "stop" {
			t.Fatalf(
				"expected a single resume from the new checkpoint, calls=%d error=%v",
				len(requests),
				err,
			)
		}
	} else if !errors.Is(err, io.ErrUnexpectedEOF) || len(requests) != 1 {
		t.Fatalf(
			"resumed across output after the checkpoint, calls=%d error=%v",
			len(requests),
			err,
		)
	}

	wantImages := 0
	if kind == "file_path" {
		wantImages = 1
	}

	if references != 1 || links != wantImages || len(saved) != wantImages {
		t.Fatalf("references=%d links=%d files=%d", references, links, len(saved))
	}
}
