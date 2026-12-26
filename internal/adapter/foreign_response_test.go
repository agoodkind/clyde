package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/files"
	"goodkind.io/clyde/internal/adapter/openaiimport"
	"goodkind.io/clyde/internal/adapter/responsestore"
)

const (
	importTestKey      = "fixture-project-key"
	importRootInput    = `{"id":"msg_user_root","type":"message","role":"user","content":[{"type":"input_text","text":"root question"},{"type":"input_file","file_id":"file-probe"}]}`
	importRootOutput   = `{"id":"msg_assistant_root","type":"message","role":"assistant","content":[{"type":"output_text","text":"root answer"}]}`
	importChildInput   = `{"id":"msg_user_child","type":"message","role":"user","content":"child question"}`
	importChildOutput  = `{"id":"msg_assistant_child","type":"message","role":"assistant","content":[{"type":"output_text","text":"child answer"}]}`
	importOpaqueOutput = `{"id":"rs_opaque","type":"reasoning","encrypted_content":"provider-encrypted-value","summary":[]}`
)

type importFixture struct {
	calls []string
}

func (fixture *importFixture) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	const data = "private file value"
	if req.Header.Get("Authorization") != "Bearer "+importTestKey ||
		req.URL.Host != "api.openai.com" {
		w.WriteHeader(http.StatusForbidden)

		return
	}

	path := req.URL.Path
	fixture.calls = append(fixture.calls, path)
	switch path {
	case "/v1/responses/resp_root":
		_, _ = io.WriteString(
			w,
			`{"object":"response","status":"completed","id":"resp_root","model":"gpt-fixture","previous_response_id":null,"output":[`+importRootOutput+`,`+importOpaqueOutput+`]}`,
		)
	case "/v1/responses/resp_root/input_items":
		_, _ = io.WriteString(
			w,
			`{"object":"list","data":[`+importRootInput+`],"first_id":"msg_user_root","last_id":"msg_user_root","has_more":false}`,
		)
	case "/v1/responses/resp_child":
		_, _ = io.WriteString(
			w,
			`{"object":"response","status":"completed","id":"resp_child","model":"gpt-fixture","previous_response_id":"resp_root","output":[`+importChildOutput+`]}`,
		)
	case "/v1/responses/resp_child/input_items":
		if req.URL.Query().Get("after") == "" {
			_, _ = io.WriteString(
				w,
				`{"object":"list","data":[`+importRootInput+`,`+importRootOutput+`],"first_id":"msg_user_root","last_id":"msg_assistant_root","has_more":true}`,
			)

			return
		}

		if req.URL.Query().Get("after") == "msg_assistant_root" {
			_, _ = io.WriteString(
				w,
				`{"object":"list","data":[`+importChildInput+`],"first_id":"msg_user_child","last_id":"msg_user_child","has_more":false}`,
			)

			return
		}

		w.WriteHeader(http.StatusBadRequest)
	case "/v1/files/file-probe":
		_, _ = fmt.Fprintf(w, `{"id":"file-probe","filename":"probe.txt","bytes":%d}`, len(data))
	case "/v1/files/file-probe/content":
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, data)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestContinueImportedOpenAIResponse(t *testing.T) {
	fixture := new(importFixture)
	forwarded := make(chan string, 2)
	server := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			payload, err := io.ReadAll(req.Body)
			if err != nil {
				t.Error(err)
			}

			forwarded <- string(payload)
			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"Clyde reply"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}`+"\n\n",
			)
		}),
	)
	server.token = "listener-test-token"
	server.deps.Responses = responsestore.Store{Dir: filepath.Join(t.TempDir(), "responses")}
	transport := sdkTransport{handler: fixture}
	server.deps.OpenAIResponses = openaiimport.NewClient(importTestKey, transport)
	storage := files.Store{Dir: filepath.Join(t.TempDir(), "files")}
	server.deps.Files = storage.WithOpenAI(importTestKey, &http.Client{Transport: transport})

	unauthorized := requestImportedResponse(t, server, "", "resp_child", false)
	if unauthorized.Code != http.StatusUnauthorized || len(fixture.calls) != 0 {
		t.Fatalf(
			"unauthorized import returned %d with %d OpenAI requests",
			unauthorized.Code,
			len(fixture.calls),
		)
	}

	for _, store := range []bool{false, true} {
		server.cfg.MaxChatRequestBodyBytes = new(int64)
		response := requestImportedResponse(t, server, server.token, "resp_child", store)
		if response.Code != http.StatusOK {
			t.Fatalf(
				"continue imported response: HTTP %d %s",
				response.Code,
				response.Body.String(),
			)
		}

		assertImportedResponse(t, server, response, <-forwarded, store)
	}

	limit := int64(160)
	server.cfg.MaxChatRequestBodyBytes = &limit
	limited := requestImportedResponse(t, server, server.token, "resp_child", false)
	if limited.Code != http.StatusBadRequest || len(forwarded) != 0 ||
		!strings.Contains(limited.Body.String(), "history exceeds the request size limit") {
		t.Fatalf("oversized history returned HTTP %d: %s", limited.Code, limited.Body.String())
	}
}

func requestImportedResponse(
	t *testing.T,
	server *Server,
	token string,
	previousID string,
	store bool,
) *httptest.ResponseRecorder {
	t.Helper()

	body := fmt.Sprintf(
		`{"model":"gemini-fixture","previous_response_id":%q,"input":"current question","store":%t}`,
		previousID,
		store,
	)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.mux.ServeHTTP(
		rec,
		req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "openai")),
	)

	return rec
}

func assertImportedResponse(
	t *testing.T,
	server *Server,
	response *httptest.ResponseRecorder,
	forwarded string,
	store bool,
) {
	t.Helper()

	last := -1

	for _, want := range []string{
		"root question",
		"private file value",
		"root answer",
		"child question",
		"child answer",
		"current question",
	} {
		index := strings.Index(forwarded, want)
		if index <= last || strings.Count(forwarded, want) != 1 {
			t.Fatalf("unexpected order or repetition of %q: %s", want, forwarded)
		}

		last = index
	}

	if strings.Contains(forwarded, "resp_child") ||
		strings.Contains(forwarded, "provider-encrypted-value") {
		t.Fatal("the translation provider received OpenAI replay state")
	}

	var output struct {
		ID       string `json:"id"`
		Previous string `json:"previous_response_id"`
	}
	if json.Unmarshal(response.Body.Bytes(), &output) != nil || output.Previous != "resp_child" ||
		strings.HasPrefix(output.ID, responsestore.IDPrefix) != store {
		t.Fatalf("unexpected response IDs or retention: %s", response.Body.Bytes())
	}

	if !store {
		return
	}

	saved, err := server.deps.Responses.Read(t.Context(), output.ID, time.Now())
	if err != nil || !strings.Contains(string(saved.Input), "file-probe") ||
		!strings.Contains(string(saved.Input), "msg_assistant_root") ||
		strings.Contains(string(saved.Input), "private file value") {
		t.Fatalf("unexpected stored import history: %q (%v)", saved.Input, err)
	}
}
