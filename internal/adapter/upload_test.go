package adapter

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResponsesStreamValidation(t *testing.T) {
	var calls atomic.Int32
	server := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
		}),
	)
	limit := int64(2048)
	server.cfg.MaxChatRequestBodyBytes = &limit
	const first = `{"model":"gemini-fixture","input":[{"role":"user","content":"`

	body := first + strings.Repeat("x", 1100) + `"}]`
	for _, tc := range []struct {
		name, body string
		large      bool
	}{
		{"late malformed JSON", body + `,"stream":`, false},
		{"second object", body + `}{}`, false},
		{"duplicate model", body + `,"model":"gpt-future"}`, false},
		{"late invalid field", body + `,"stream":42}`, false},
		{"over limit", body + "}" + strings.Repeat(" ", 2049-len(body)-1), true},
	} {
		for _, encoding := range []string{"identity", "zstd"} {
			t.Run(
				tc.name+"/"+encoding,
				func(t *testing.T) {
					data := []byte(tc.body)
					if encoding == "zstd" {
						data = zstdEncodeNativeResponseBody(t, data)
					}

					req := httptest.NewRequest(
						http.MethodPost,
						"/v1/responses",
						bytes.NewReader(data),
					)
					req.ContentLength = -1
					req.Header.Set("Content-Encoding", encoding)
					rec := httptest.NewRecorder()
					sdkHandler(server, "openai").ServeHTTP(rec, req)
					if rec.Code != http.StatusBadRequest || calls.Load() != 0 {
						t.Fatalf("status %d, provider calls %d", rec.Code, calls.Load())
					}

					if tc.large && !strings.Contains(rec.Body.String(), "2048 bytes") {
						t.Fatalf("size error: %s", rec.Body)
					}
				},
			)
		}
	}
}

func TestResponsesStreamProjection(t *testing.T) {
	const input = `"input":[{"role":"user","content":[{"type":"input_text","text":"first prompt"}]},{"type":"function_call","call_id":"call_a","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_a","output":"tool result"}]`
	const model = `"model":"gemini-fixture"`
	const tail = `,"instructions":"system text","stream":true}`
	server := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}

			for _, want := range []string{"first prompt", "system text", "lookup", "tool result"} {
				if !bytes.Contains(data, []byte(want)) {
					t.Errorf("missing %s", want)
				}
			}

			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}}}`+"\n\n",
			)
		}),
	)

	for _, body := range []string{
		"{" + model + "," + input + tail,
		"{" + input + "," + model + tail,
	} {
		for _, listener := range []string{"openai", "cursor"} {
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			req.Header.Set("X-Codex-Turn-Metadata", nativeTurnMetadata(t))
			rec := httptest.NewRecorder()
			sdkHandler(server, listener).ServeHTTP(rec, req)
			if rec.Code != http.StatusOK ||
				!strings.Contains(rec.Body.String(), "response.completed") {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
		}
	}
}

func TestUnlimitedCompressedUpload(t *testing.T) {
	const body = `{"model":"gemini-fixture","input":"hello","stream":true}`
	const size = (32 << 20) + 1

	data := bytes.Repeat([]byte(" "), size)
	copy(data, body)
	compressed := zstdEncodeNativeResponseBody(t, data)
	server := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}}}`+"\n\n",
			)
		}),
	)
	limit := int64(0)
	server.cfg.MaxChatRequestBodyBytes = &limit
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(compressed))
	req.ContentLength = -1
	req.Header.Set("Content-Encoding", "zstd")
	rec := httptest.NewRecorder()
	sdkHandler(server, "cursor").ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "response.completed") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

func TestResponsesToolOutputNormalizationStreamedAndBuffered(t *testing.T) {
	const pngDataURI = "data:image/png;base64,AQ=="
	const model = `"model":"gemini-fixture"`
	const input = `"input":[` +
		`{"role":"user","content":[{"type":"input_text","text":"inspect"}]},` +
		`{"type":"custom_tool_call","call_id":"call_1","name":"screenshot","input":"{}"},` +
		`{"type":"custom_tool_call_output","call_id":"call_1","output":[{"type":"input_text","text":"Captured"},{"type":"input_image","image_url":"` + pngDataURI + `"}]}` +
		`]`
	const tail = `,"stream":true}`

	type wirePart struct {
		FunctionResponse *struct {
			Response struct {
				Output string `json:"output"`
			} `json:"response"`
			Parts []struct {
				InlineData *struct {
					MIMEType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"functionResponse"`
		InlineData *struct {
			MIMEType string `json:"mimeType"`
			Data     string `json:"data"`
		} `json:"inlineData"`
	}
	type wireEnvelope struct {
		Request struct {
			Contents []struct {
				Parts []wirePart `json:"parts"`
			} `json:"contents"`
		} `json:"request"`
	}

	var captured [][]byte
	server := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upstream body: %v", err)
			}

			captured = append(captured, raw)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"seen"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}}`+"\n\n",
			)
		}),
	)

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "streamed", body: "{" + model + "," + input + tail},
		{name: "buffered", body: "{" + input + "," + model + tail},
	} {
		for _, listener := range []string{"openai", "cursor"} {
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			sdkHandler(server, listener).ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf(
					"%s/%s status = %d body = %s",
					tc.name,
					listener,
					rec.Code,
					rec.Body.String(),
				)
			}
		}
	}

	if len(captured) != 4 {
		t.Fatalf("captured %d upstream requests, want 4", len(captured))
	}

	for idx, body := range captured {
		var envelope wireEnvelope
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatalf("upstream[%d] decode: %v", idx, err)
		}

		contents := envelope.Request.Contents
		if len(contents) != 3 || len(contents[2].Parts) != 1 {
			t.Fatalf("upstream[%d] tool turn parts = %+v, want 1 part", idx, contents)
		}

		toolParts := contents[2].Parts
		if toolParts[0].InlineData != nil || toolParts[0].FunctionResponse == nil ||
			toolParts[0].FunctionResponse.Response.Output != "Captured" {
			t.Fatalf("upstream[%d] functionResponse = %+v", idx, toolParts[0].FunctionResponse)
		}

		nested := toolParts[0].FunctionResponse.Parts
		if len(nested) != 1 || nested[0].InlineData == nil ||
			nested[0].InlineData.MIMEType != "image/png" ||
			nested[0].InlineData.Data != "AQ==" {
			t.Fatalf("upstream[%d] functionResponse.parts = %+v", idx, nested)
		}
	}
}
