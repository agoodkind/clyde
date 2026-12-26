package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"goodkind.io/clyde/internal/config"
)

func TestFileRoutes(t *testing.T) {
	server, _ := newLoggingServer(t, config.LoggingConfig{})
	run := func(listener, method, path, auth string, body io.Reader, mime string) *httptest.ResponseRecorder {
		ctx := context.WithValue(t.Context(), ingressLabelKey{}, listener)
		req := httptest.NewRequestWithContext(ctx, method, path, body)
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", mime)
		response := httptest.NewRecorder()
		server.mux.ServeHTTP(response, req)

		return response
	}
	if got := run("openai", "GET", "/v1/files", "", nil, ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("without adapter authentication got %d", got.Code)
	}

	server.token = "fixture"
	server.deps.Files.Dir = t.TempDir()
	if got := run("cursor", "GET", "/v1/files", "", nil, ""); got.Code != http.StatusBadRequest {
		t.Fatalf("Cursor authentication error got %d", got.Code)
	}

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if err := writer.WriteField("purpose", "user_data"); err != nil {
		t.Fatal(err)
	}

	content, err := writer.CreateFormFile("file", "report.txt")
	if err != nil {
		t.Fatal(err)
	}

	if _, err = io.WriteString(content, "contents"); err != nil {
		t.Fatal(err)
	}

	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}

	const auth = "Bearer fixture"
	response := run("openai", "POST", "/v1/files", auth, &buf, writer.FormDataContentType())
	var uploaded struct {
		ID       string
		Filename string
		Bytes    int64
		Created  int64 `json:"created_at"`
		Expires  int64 `json:"expires_at"`
	}
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &uploaded) != nil ||
		uploaded.ID == "" ||
		uploaded.Filename != "report.txt" ||
		uploaded.Bytes != 8 ||
		uploaded.Expires-uploaded.Created != 2592000 {
		t.Fatalf("upload returned %d: %s", response.Code, response.Body)
	}

	path := "/v1/files/" + uploaded.ID
	if got := run("cursor", "GET", path+"/content", auth, nil, ""); got.Code != 200 ||
		got.Body.String() != "contents" {
		t.Fatalf("shared download got %d %s", got.Code, got.Body)
	}

	if got := run("openai", "GET", path, auth, nil, ""); got.Code != 200 ||
		!bytes.Contains(got.Body.Bytes(), []byte(uploaded.ID)) {
		t.Fatalf("metadata got %d %s", got.Code, got.Body)
	}

	if got := run("cursor", "GET", "/v1/files?purpose=user_data", auth, nil, ""); got.Code != 200 ||
		!bytes.Contains(got.Body.Bytes(), []byte(uploaded.ID)) {
		t.Fatalf("list got %d %s", got.Code, got.Body)
	}

	if got := run("cursor", "DELETE", path, auth, nil, ""); got.Code != 200 ||
		!bytes.Contains(got.Body.Bytes(), []byte(`"deleted":true`)) {
		t.Fatalf("delete got %d %s", got.Code, got.Body)
	}

	if got := run("openai", "GET", path, auth, nil, ""); got.Code != 404 {
		t.Fatalf("deleted file got %d", got.Code)
	}

	cursor := "/v1/files?after=" + uploaded.ID
	if got := run("openai", "GET", cursor, auth, nil, ""); got.Code != http.StatusBadRequest {
		t.Fatalf("deleted cursor got %d %s", got.Code, got.Body)
	}
}
