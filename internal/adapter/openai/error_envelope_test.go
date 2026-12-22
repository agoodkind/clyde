package openai

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"goodkind.io/clyde/internal/adapter/errcontract"
)

func TestErrorRendererIncludesClydeDiagnostics(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	info := errcontract.ErrorInfo{
		Type:    "invalid_request_error",
		Code:    "upstream_failed",
		Message: "upstream failed",
		Param:   "",
		Diagnostics: &errcontract.ErrorDiagnostics{
			RequestID:  "chatcmpl-test",
			Provider:   "codex",
			ModelAlias: "clyde-codex-5.5-high",
			LogHint:    "adapter/http/errors.jsonl request_id=chatcmpl-test",
		},
	}

	if err := NewErrorRenderer().Render(rec, http.StatusBadRequest, info); err != nil {
		t.Fatalf("Render: %v", err)
	}

	var out ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
	}

	if out.Error.Message != "upstream failed" || out.Error.Type != "invalid_request_error" ||
		out.Error.Code != "upstream_failed" {
		t.Fatalf("canonical fields changed: %+v", out.Error)
	}

	if out.Error.Clyde == nil {
		t.Fatalf("missing Clyde diagnostics: %+v", out.Error)
	}

	if out.Error.Clyde.RequestID != "chatcmpl-test" {
		t.Fatalf("request_id=%q", out.Error.Clyde.RequestID)
	}

	if out.Error.Clyde.Provider != "codex" || out.Error.Clyde.ModelAlias != "clyde-codex-5.5-high" {
		t.Fatalf("routing details=%+v", out.Error.Clyde)
	}
}

func TestErrorRendererOmitsEmptyClydeDiagnostics(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	info := errcontract.ErrorInfo{
		Type:        "invalid_request_error",
		Code:        "invalid_request",
		Message:     "bad request",
		Param:       "",
		Diagnostics: nil,
	}

	if err := NewErrorRenderer().Render(rec, http.StatusBadRequest, info); err != nil {
		t.Fatalf("Render: %v", err)
	}

	var out ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
	}

	if out.Error.Clyde != nil {
		t.Fatalf("unexpected Clyde diagnostics: %+v", out.Error.Clyde)
	}
}
