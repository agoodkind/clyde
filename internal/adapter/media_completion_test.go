package adapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/files"
	"goodkind.io/clyde/internal/adapter/render"
)

const (
	generatedPNG    = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	imageCandidate  = `"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + generatedPNG + `"}}]}`
	sourceCandidate = `"citationMetadata":{"citations":[{"uri":"https://example.org/source"}]}`
)

func generatedFrame(candidate string) string {
	return `data: {"response":{"candidates":[{` + candidate + `}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}` + "\n\n"
}

func TestGeneratedOutputCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, stream    string
		complete, image bool
	}{
		{"image with DONE", generatedFrame(imageCandidate) + "data: [DONE]\n\n", true, true},
		{"image with STOP", generatedFrame(imageCandidate + `,"finishReason":"STOP"`), true, true},
		{"image before EOF", generatedFrame(imageCandidate), false, true},
		{"source before EOF", generatedFrame(sourceCandidate), false, false},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				synctest.Test(
					t,
					func(t *testing.T) {
						attempts := 0
						srv := newAntigravityGenerationFixture(
							t,
							http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
								attempts++
								_, _ = io.WriteString(w, tc.stream)
							}),
						)
						srv.token = "fixture"
						srv.deps.Files.Dir = t.TempDir()
						ctx := context.WithValue(t.Context(), ingressLabelKey{}, "openai")
						req := httptest.NewRequestWithContext(
							ctx,
							http.MethodPost,
							"/v1/responses",
							strings.NewReader(
								`{"model":"gemini-fixture","input":"draw","stream":true}`,
							),
						)
						req.Header.Set("Content-Type", "application/json")
						req.Header.Set("Authorization", "Bearer fixture")
						result := httptest.NewRecorder()
						srv.mux.ServeHTTP(result, req)
						body := result.Body.String()
						complete := strings.Contains(body, "event: response.completed")
						failed := strings.Contains(body, "event: response.failed")
						if result.Code != http.StatusOK || attempts != 1 ||
							complete != tc.complete || failed == tc.complete {
							t.Fatalf(
								"HTTP %d attempts=%d completed=%t failed=%t",
								result.Code,
								attempts,
								complete,
								failed,
							)
						}

						if strings.Count(
							body,
							"event: response.output_text.annotation.added",
						) != 1 {
							t.Fatal("missing or repeated annotation")
						}

						if tc.image {
							checkGeneratedImage(t, ctx, srv, body)
						} else if !strings.Contains(
							body,
							`"type":"url_citation"`,
						) || !strings.Contains(body, "https://example.org/source") {
							t.Fatal("missing source")
						}
					},
				)
			},
		)
	}
}

func checkGeneratedImage(t *testing.T, ctx context.Context, srv *Server, body string) {
	t.Helper()
	saved, more, err := srv.deps.Files.List(ctx, files.Query{Limit: 1})
	if err != nil || more || len(saved) != 1 {
		t.Fatalf("unexpected image files: %+v, more=%t error=%v", saved, more, err)
	}

	if !strings.Contains(body, fmt.Sprintf(`"file_id":%q`, saved[0].ID)) {
		t.Fatal("the annotation did not reference the saved image")
	}

	get := httptest.NewRequestWithContext(
		ctx,
		http.MethodGet,
		"/v1/files/"+saved[0].ID+"/content",
		nil,
	)
	get.Header.Set("Authorization", "Bearer fixture")
	download := httptest.NewRecorder()
	srv.mux.ServeHTTP(download, get)
	expected, err := base64.StdEncoding.DecodeString(generatedPNG)
	if err != nil || download.Code != http.StatusOK || !bytes.Equal(
		download.Body.Bytes(),
		expected,
	) {
		t.Fatal("incorrect image download")
	}
}

type failingAnnotationWriter struct{ links int }

func (*failingAnnotationWriter) Flush() error { return nil }

func (writer *failingAnnotationWriter) WriteEvent(event render.Event) error {
	switch event.(type) {
	case render.TextDelta:
		writer.links++
	case render.Reference:
		return io.ErrUnexpectedEOF
	}

	return nil
}

func TestGeneratedAnnotationWriteFailure(t *testing.T) {
	for _, candidate := range []string{imageCandidate, sourceCandidate} {
		ctx := files.WithOutputStore(t.Context(), files.Store{Dir: t.TempDir()})
		writer := &failingAnnotationWriter{}
		_, err := antigravity.ReadStream(ctx, strings.NewReader(generatedFrame(candidate)), writer)
		if writer.links != 1 || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("links=%d error=%v", writer.links, err)
		}
	}
}
