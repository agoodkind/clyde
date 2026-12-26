package adapter

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/files"
)

func TestGeneratedFilesAndSources(t *testing.T) {
	const stream = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"Hi"}]},"citationMetadata":{"citations":[{"startIndex":0,"endIndex":2,"uri":"https://example.org/citation","title":"Citation"}]},"groundingMetadata":{"groundingChunks":[{"web":{"uri":"https://example.org/source","title":"Source"}}],"groundingSupports":[{"segment":{"startIndex":0,"endIndex":2},"groundingChunkIndices":[0]}]}}]}}

data: {"response":{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"AQID"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}

`
	upstream := http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, stream) },
	)
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/responses"} {
		for _, streaming := range []bool{false, true} {
			for _, listener := range []string{"openai", "cursor"} {
				backend := newAntigravityRoutingServer(t, upstream)
				backend.token = "fixture"
				backend.deps.Files.Dir = t.TempDir()
				ctx := context.WithValue(t.Context(), ingressLabelKey{}, listener)
				payload := `{"model":"gemini-fixture","messages":[{"role":"user","content":"draw"}]}`
				if endpoint == "/v1/responses" {
					payload = `{"model":"gemini-fixture","input":"draw"}`
				}
				if streaming {
					payload = strings.TrimSuffix(payload, "}") + `,"stream":true}`
				}
				req := httptest.NewRequestWithContext(
					ctx,
					http.MethodPost,
					endpoint,
					strings.NewReader(payload),
				)
				req.Header.Set("Authorization", "Bearer fixture")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				backend.mux.ServeHTTP(rec, req)
				filesPage, more, err := backend.deps.Files.List(ctx, files.Query{Limit: 1})
				if err != nil || more || len(filesPage) != 1 {
					t.Fatalf(
						"missing output file: %s %t %s %s",
						endpoint,
						streaming,
						listener,
						rec.Body,
					)
				}
				if streaming && endpoint == "/v1/responses" &&
					!strings.Contains(rec.Body.String(), "response.output_text.annotation.added") {
					t.Fatalf("missing annotation event: %s", rec.Body)
				}
				for _, value := range []string{
					"https://example.org/citation",
					"https://example.org/source",
					`"type":"file_path"`,
					`"file_id":"` + filesPage[0].ID + `"`,
					`"start_index":0`,
					`"end_index":2`,
				} {
					if rec.Code != 200 || !strings.Contains(rec.Body.String(), value) {
						t.Fatalf(
							"%s %t %s omitted %s: %s",
							endpoint,
							streaming,
							listener,
							value,
							rec.Body,
						)
					}
				}
				download := httptest.NewRequestWithContext(
					ctx,
					http.MethodGet,
					"/v1/files/"+filesPage[0].ID+"/content",
					nil,
				)
				download.Header.Set("Authorization", "Bearer fixture")
				output := httptest.NewRecorder()
				backend.mux.ServeHTTP(output, download)
				if output.Code != 200 || !bytes.Equal(output.Body.Bytes(), []byte{1, 2, 3}) {
					t.Fatalf("incorrect download %d: %s", output.Code, output.Body)
				}
			}
		}
	}
}
