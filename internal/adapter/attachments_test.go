package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/files"
)

func TestFileTranslation(t *testing.T) {
	requests := make(chan []byte, 12)
	server := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}

			requests <- body
			_, _ = io.WriteString(
				w,
				`data: {"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}}`+"\n\n",
			)
		}),
	)
	server.deps.Files.Dir = t.TempDir()
	server.token = "fixture"
	stored, err := server.deps.Files.Save(
		t.Context(),
		files.Upload{Filename: "report.pdf", Purpose: "user_data", MIMEType: "application/pdf"},
		strings.NewReader("%PDF-1.4"),
	)
	if err != nil {
		t.Fatal(err)
	}

	send := func(path, body string) *httptest.ResponseRecorder {
		ctx := context.WithValue(t.Context(), ingressLabelKey{}, "openai")
		request := httptest.NewRequestWithContext(
			ctx,
			http.MethodPost,
			path,
			strings.NewReader(body),
		)
		request.Header.Set("Authorization", "Bearer fixture")
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		server.mux.ServeHTTP(recorder, request)

		return recorder
	}
	for _, tc := range []struct{ name, path, body string }{
		{
			"projected",
			"/v1/responses",
			`{"model":"gemini-fixture","input":[{"role":"user","content":[{"type":"input_text","text":"summarize"},{"type":"input_file","file_id":"` + stored.ID + `"}]}]}`,
		},
		{
			"buffered",
			"/v1/responses",
			`{"input":[{"role":"user","content":[{"type":"input_text","text":"summarize"},{"type":"input_file","file_data":"data:application/pdf;base64,JVBERi0xLjQ=","filename":"report.pdf"}]}],"model":"gemini-fixture"}`,
		},
		{
			"chat",
			"/v1/chat/completions",
			`{"model":"gemini-fixture","messages":[{"role":"user","content":[{"type":"text","text":"summarize"},{"type":"file","file":{"file_id":"` + stored.ID + `"}}]}]}`,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				got := send(tc.path, tc.body)
				if got.Code != 200 || len(requests) != 1 {
					t.Fatalf("got %d, %s", got.Code, got.Body)
				}

				data := <-requests
				var wire struct {
					Request struct {
						Contents []struct {
							Parts []struct {
								Text       string
								InlineData struct {
									MIMEType string
									Data     string
								}
							}
						}
					}
				}
				if json.Unmarshal(data, &wire) != nil || len(wire.Request.Contents) != 1 ||
					len(wire.Request.Contents[0].Parts) != 2 {
					t.Fatalf("missing file %s", data)
				}

				parts := wire.Request.Contents[0].Parts
				if parts[0].Text != "summarize" ||
					parts[1].InlineData.MIMEType != "application/pdf" ||
					parts[1].InlineData.Data != "JVBERi0xLjQ=" ||
					bytes.Contains(data, []byte(stored.ID)) {
					t.Fatalf("incorrect file encoding: %s", data)
				}
			},
		)
	}

	for _, input := range []string{
		`{"type":"input_image","file_id":"file-clyde-missing"}`,
		`{"type":"input_file","file_id":"file-external"}`,
		`{"type":"input_file","file_url":"https://example.org/report.pdf"}`,
		`{"type":"input_file","file_data":"data:application/pdf;base64,?"}`,
		`{"type":"input_image","file_id":"` + stored.ID + `"}`,
	} {
		got := send(
			"/v1/responses",
			`{"model":"gemini-fixture","input":[{"role":"user","content":[{"type":"input_text","text":"test"},`+input+`]}]}`,
		)
		if got.Code < 400 || len(requests) > 0 {
			t.Fatalf("unsupported file returned %d with %d upstream calls", got.Code, len(requests))
		}
	}
}
