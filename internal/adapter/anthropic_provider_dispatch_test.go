package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/anthropic"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

func TestAnthropicProviderErrorMapsClaudeAuthFailureToActionableInstruction(t *testing.T) {
	t.Parallel()

	authErr := &anthropic.AuthCredentialError{
		Message: "no usable Claude login credentials found; run `claude auth login`",
		Summary: []string{
			"credentials_file:present=false:access=false:refresh=false:expired=false:fingerprint=:error=",
		},
	}
	wrapped := fmt.Errorf("oauth token: %w", authErr)
	aerr := anthropicProviderAdapterError(wrapped)

	if aerr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("status=%d want %d", aerr.HTTPStatus, http.StatusBadRequest)
	}

	if aerr.Code != "upstream_auth_failed" {
		t.Fatalf("code=%q want upstream_auth_failed", aerr.Code)
	}

	if aerr.Class != adapterErrorUpstreamAuthFailed {
		t.Fatalf("class=%q want upstream_auth_failed", aerr.Class)
	}

	if !strings.Contains(aerr.Message, "claude auth login") {
		t.Fatalf("message missing re-auth command: %q", aerr.Message)
	}

	env := renderedOpenAIEnvelope(t, aerr)
	if env.Error.Type != "invalid_request_error" {
		t.Fatalf("rendered type=%q want invalid_request_error", env.Error.Type)
	}

	if env.Error.Code != "upstream_auth_failed" {
		t.Fatalf("rendered code=%q want upstream_auth_failed", env.Error.Code)
	}

	if !strings.Contains(env.Error.Message, "claude auth login") {
		t.Fatalf("rendered message missing re-auth command: %q", env.Error.Message)
	}
}

func TestAnthropicProviderErrorMapsUnseededFlavorToWireBaseline503(t *testing.T) {
	t.Parallel()

	err := fmt.Errorf(
		"%w: model %q has no learned claude-cli wire flavor; run claude-cli once with that model through the Clyde MITM proxy to seed it",
		anthropic.ErrFlavorUnseeded,
		"claude-unseen-4-20260610",
	)
	aerr := anthropicProviderAdapterError(err)

	if aerr.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want %d", aerr.HTTPStatus, http.StatusServiceUnavailable)
	}

	if aerr.Code != "wire_baseline_unavailable" {
		t.Fatalf("code=%q want wire_baseline_unavailable", aerr.Code)
	}

	if aerr.Class != adapterErrorBaselineMissing {
		t.Fatalf("class=%q want baseline_missing", aerr.Class)
	}

	if !strings.Contains(aerr.Message, "claude-unseen-4-20260610") {
		t.Fatalf("message missing model: %q", aerr.Message)
	}

	if !strings.Contains(
		aerr.Message,
		"run claude-cli once with that model through the Clyde MITM proxy to seed it",
	) {
		t.Fatalf("message missing seeding instruction: %q", aerr.Message)
	}

	env := renderedOpenAIEnvelope(t, aerr)
	if env.Error.Type != "invalid_request_error" {
		t.Fatalf("rendered type=%q want invalid_request_error", env.Error.Type)
	}

	if env.Error.Code != "wire_baseline_unavailable" {
		t.Fatalf("rendered code=%q want wire_baseline_unavailable", env.Error.Code)
	}

	if env.Error.Message != aerr.Message {
		t.Fatalf("rendered message=%q want %q", env.Error.Message, aerr.Message)
	}
}

func TestPrepareAnthropicProviderRequestPreservesOpenAIStreamIntent(t *testing.T) {
	t.Parallel()

	server := &Server{
		anthr: anthropic.New(
			nil,
			nil,
			anthropic.Config{
				UserAgent:          "claude-cli/2.1.123",
				SystemPromptPrefix: "You are Claude Code.",
				CCVersion:          "2.1.123",
				CCEntrypoint:       "sdk-cli",
			},
		),
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	resolved := adapterresolver.ResolvedRequest{
		Model:  "claude-sonnet-4-6",
		Effort: adapterresolver.EffortMedium,
		OpenAI: adapteropenai.ChatRequest{
			Model:  "clyde-sonnet-4.6-medium-thinking",
			Stream: true,
			Messages: []adapteropenai.ChatMessage{
				{
					Role:    "user",
					Content: []byte(`"Say ok."`),
				},
			},
		},
		ContextBudget: adapterresolver.ContextBudget{InputTokens: 200000, OutputTokens: 64000},
	}

	prepared, err := server.prepareAnthropicProviderRequest(
		context.Background(),
		resolved,
		"req-stream",
	)
	if err != nil {
		t.Fatalf("prepareAnthropicProviderRequest() error = %v", err)
	}

	if !prepared.Stream {
		t.Fatalf("prepared.Stream = false, want true")
	}

	if prepared.Request.Stream {
		t.Fatalf("prepared.Request.Stream = true, want false before execution")
	}
}

func TestPrepareAnthropicProviderRequestPreservesResponsesControls(t *testing.T) {
	t.Parallel()

	promptCaching := true
	server := &Server{
		cfg: config.AdapterConfig{
			ClientIdentity: config.AdapterClientIdentity{
				PromptCachingEnabled: &promptCaching,
				PromptCacheTTL:       "1h",
				PromptCacheScope:     "organization",
			},
		},
		anthr: anthropic.New(
			nil,
			nil,
			anthropic.Config{
				UserAgent:          "claude-cli/2.1.123",
				SystemPromptPrefix: "You are Claude Code.",
				CCVersion:          "2.1.123",
				CCEntrypoint:       "sdk-cli",
			},
		),
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	maxOutputTokens := 300
	maxCompletionTokens := 200
	maxTokens := 100
	temperature := 0.7
	topP := 0.4
	resolved := adapterresolver.ResolvedRequest{
		Provider:             adapterresolver.ProviderAnthropic,
		Model:                "claude-sonnet-4-6",
		Effort:               adapterresolver.EffortMedium,
		MaxOutputTokens:      300,
		Thinking:             "enabled",
		ThinkingBudgetTokens: 128,
		OpenAI: adapteropenai.ChatRequest{
			Model:           "claude-future",
			Stream:          true,
			MaxOutputTokens: &maxOutputTokens,
			MaxComplTokens:  &maxCompletionTokens,
			MaxTokens:       &maxTokens,
			Temperature:     &temperature,
			TopP:            &topP,
			Stop:            json.RawMessage(`["END"]`),
			ResponseFormat: json.RawMessage(
				`{"type":"json_schema","json_schema":{"name":"answer","schema":{"type":"object"}}}`,
			),
			Tools: []adapteropenai.Tool{
				{
					Type: "function",
					Function: adapteropenai.ToolFunctionSchema{
						Name:       "lookup",
						Parameters: json.RawMessage(`{"type":"object"}`),
					},
				},
			},
			Messages: []adapteropenai.ChatMessage{
				{
					Role:    "user",
					Content: json.RawMessage(`"Say ok."`),
				},
			},
		},
	}

	prepared, err := server.prepareAnthropicProviderRequest(
		context.Background(),
		resolved,
		"req-controls",
	)
	if err != nil {
		t.Fatalf("prepareAnthropicProviderRequest() error = %v", err)
	}

	if prepared.Request.MaxTokens != maxOutputTokens {
		t.Fatalf(
			"max tokens = %d, want max_output_tokens %d",
			prepared.Request.MaxTokens,
			maxOutputTokens,
		)
	}

	if prepared.Request.Temperature == nil || *prepared.Request.Temperature != temperature {
		t.Fatalf("temperature = %v, want %v", prepared.Request.Temperature, temperature)
	}

	if prepared.Request.TopP == nil || *prepared.Request.TopP != topP {
		t.Fatalf("top_p = %v, want %v", prepared.Request.TopP, topP)
	}

	if len(prepared.Request.StopSequences) != 1 || prepared.Request.StopSequences[0] != "END" {
		t.Fatalf("stop sequences = %v, want [END]", prepared.Request.StopSequences)
	}

	if prepared.Request.Thinking == nil || prepared.Request.Thinking.Type != "enabled" ||
		prepared.Request.Thinking.BudgetTokens != 128 {
		t.Fatalf("thinking = %+v, want enabled budget 128", prepared.Request.Thinking)
	}

	if len(prepared.Request.Tools) != 1 || prepared.Request.Tools[0].Name != "lookup" {
		t.Fatalf("tools = %+v, want lookup", prepared.Request.Tools)
	}

	if len(prepared.Request.SystemBlocks) == 0 ||
		prepared.Request.SystemBlocks[len(prepared.Request.SystemBlocks)-1].CacheControl == nil {
		t.Fatalf(
			"system cache controls = %+v, want final cache breakpoint",
			prepared.Request.SystemBlocks,
		)
	}

	if prepared.JSONCoercion.Coerce == nil || prepared.JSONCoercion.Validate == nil {
		t.Fatalf("structured output coercion = %+v, want configured hooks", prepared.JSONCoercion)
	}

	if !prepared.Stream || prepared.Request.Stream {
		t.Fatalf(
			"stream intent = prepared:%v request:%v, want true:false",
			prepared.Stream,
			prepared.Request.Stream,
		)
	}
}

func TestAnthropicProviderErrorResponseMapsUpstreamRateLimitToCursorSafeInvalidRequest(
	t *testing.T,
) {
	t.Parallel()

	upstreamErr := &anthropic.UpstreamError{
		Classification: anthropic.Classify(
			&http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}},
			nil,
		),
		Status:  http.StatusTooManyRequests,
		Message: "rate limit reached",
	}
	aerr := anthropicProviderAdapterError(upstreamErr)

	// This intentionally does not preserve HTTP 429 or OpenAI
	// rate_limit_error on the Cursor/OpenAI surface. Cursor treats that
	// pair as a user-provided API-key failure and replaces Clyde's real
	// Anthropic message with fallback chrome. The contract here is the
	// Codex context-limit style: invalid_request_error with the actual
	// message in error.message, while the original 429 remains available
	// to logs and diagnostics through UpstreamStatus.
	if aerr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("status=%d want %d", aerr.HTTPStatus, http.StatusBadRequest)
	}

	if aerr.Code != "upstream_rate_limited" {
		t.Fatalf("adapter error=%+v", aerr)
	}

	if aerr.Message != "rate limit reached" {
		t.Fatalf("message=%q", aerr.Message)
	}

	if aerr.UpstreamStatus != http.StatusTooManyRequests {
		t.Fatalf("upstream status=%d want %d", aerr.UpstreamStatus, http.StatusTooManyRequests)
	}

	env := renderedOpenAIEnvelope(t, aerr)
	if env.Error.Type != "invalid_request_error" || env.Error.Code != "upstream_rate_limited" {
		t.Fatalf("rendered envelope=%+v", env.Error)
	}
}

// TestAnthropicProviderErrorResponseMapsSSEErrorEventToTypedClass
// pins the CLYDE-439 contract that an Anthropic SSE `event: error`
// frame on a 200 stream surfaces in the OpenAI route family envelope
// with the typed upstream class derived from the Anthropic envelope
// `error.type`, not the generic `upstream_failed`. The upstream HTTP
// status was 200; only the SSE error frame carries the routing
// signal. Verifies all five documented error.type values.
func TestAnthropicProviderErrorResponseMapsSSEErrorEventToTypedClass(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		kind     anthropic.ErrorKind
		wantCode string
	}{
		{name: "rate_limit", kind: anthropic.ErrorKindRateLimit, wantCode: "upstream_rate_limited"},
		{name: "overloaded", kind: anthropic.ErrorKindOverloaded, wantCode: "upstream_failed"},
		{name: "authentication", kind: anthropic.ErrorKindAuth, wantCode: "upstream_auth_failed"},
		{
			name:     "invalid_request",
			kind:     anthropic.ErrorKindInvalidRequest,
			wantCode: "invalid_request",
		},
		{name: "api", kind: anthropic.ErrorKindAPI, wantCode: "upstream_failed"},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				upstreamErr := &anthropic.UpstreamError{
					Classification: anthropic.Classification{
						Class: anthropic.ResponseClassFatalError,
					},
					Status:    0,
					Message:   "Rate limited",
					ErrorType: tc.kind,
				}
				aerr := anthropicProviderAdapterError(upstreamErr)
				if aerr.HTTPStatus != http.StatusBadRequest {
					t.Fatalf("status=%d want %d", aerr.HTTPStatus, http.StatusBadRequest)
				}

				if aerr.Code != tc.wantCode {
					t.Fatalf("code=%q want %q", aerr.Code, tc.wantCode)
				}

				env := renderedOpenAIEnvelope(t, aerr)
				if env.Error.Type != "invalid_request_error" {
					t.Fatalf("rendered type=%q want invalid_request_error", env.Error.Type)
				}

				if env.Error.Code != tc.wantCode {
					t.Fatalf("rendered code=%q want %q", env.Error.Code, tc.wantCode)
				}
			},
		)
	}
}

// TestAnthropicProviderErrorResponseWordsOverloadedForCursorPassthrough
// pins the client-visible wording for an Anthropic capacity shed on the
// OpenAI route family. Cursor's backend erases error.message when the
// text looks like a rate limit ("overloaded_error: Overloaded" lands in
// its canned API-key-rate-limit bucket), so both spellings of the shed
// (HTTP 529 and the SSE overloaded_error frame on a 200 stream) must
// surface the neutral wording instead of the upstream text. The rule is
// documented in docs/cursor.md.
func TestAnthropicProviderErrorResponseWordsOverloadedForCursorPassthrough(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		upstreamErr *anthropic.UpstreamError
	}{
		{
			name: "sse overloaded_error frame on 200 stream",
			upstreamErr: &anthropic.UpstreamError{
				Classification: anthropic.Classification{
					Class:     anthropic.ResponseClassRetryableError,
					Retryable: true,
				},
				Status:    0,
				Message:   "anthropic error: overloaded_error: Overloaded",
				ErrorType: anthropic.ErrorKindOverloaded,
			},
		},
		{
			name: "http 529 status with raw error body",
			upstreamErr: &anthropic.UpstreamError{
				Classification: anthropic.Classification{
					Class:     anthropic.ResponseClassRetryableError,
					Retryable: true,
				},
				Status:    529,
				Message:   `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
				ErrorType: anthropic.ErrorKindNone,
			},
		},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				aerr := anthropicProviderAdapterError(tc.upstreamErr)
				if aerr.HTTPStatus != http.StatusBadRequest {
					t.Fatalf("status=%d want %d", aerr.HTTPStatus, http.StatusBadRequest)
				}

				if aerr.Code != "upstream_failed" {
					t.Fatalf("code=%q want upstream_failed", aerr.Code)
				}

				if aerr.Message != anthropicOverloadedClientMessage {
					t.Fatalf("message=%q want %q", aerr.Message, anthropicOverloadedClientMessage)
				}

				if aerr.UpstreamStatus != tc.upstreamErr.Status {
					t.Fatalf(
						"upstream status=%d want %d",
						aerr.UpstreamStatus,
						tc.upstreamErr.Status,
					)
				}

				env := renderedOpenAIEnvelope(t, aerr)
				if env.Error.Type != "invalid_request_error" ||
					env.Error.Code != "upstream_failed" {
					t.Fatalf("rendered envelope=%+v", env.Error)
				}

				// The boundary suffixes the rendered message with the Clyde
				// request id diagnostic, so pin the prefix rather than equality.
				if !strings.HasPrefix(env.Error.Message, anthropicOverloadedClientMessage) {
					t.Fatalf(
						"rendered message=%q want prefix %q",
						env.Error.Message,
						anthropicOverloadedClientMessage,
					)
				}
			},
		)
	}
}

func TestAnthropicProviderErrorResponseMapsWrappedTransportFailure(t *testing.T) {
	t.Parallel()

	upstreamErr := &anthropic.UpstreamError{
		Classification: anthropic.Classify(nil, errors.New("connection reset")),
		Cause:          errors.New("connection reset"),
	}
	aerr := anthropicProviderAdapterError(errors.Join(errors.New("collect failed"), upstreamErr))

	// Cursor BYOK never sees HTTP 5xx + server_error; the boundary
	// flips wrapped transport failures into a Cursor-safe
	// invalid_request_error envelope.
	if aerr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("status=%d want %d", aerr.HTTPStatus, http.StatusBadRequest)
	}

	if aerr.Message == "" {
		t.Fatalf("message must not be empty")
	}

	env := renderedOpenAIEnvelope(t, aerr)
	if env.Error.Type != "invalid_request_error" {
		t.Fatalf("rendered envelope=%+v", env.Error)
	}
}

func TestAnthropicIngressProviderErrorPreservesNativeRateLimitShape(t *testing.T) {
	t.Parallel()

	upstreamErr := &anthropic.UpstreamError{
		Classification: anthropic.Classify(
			&http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}},
			nil,
		),
		Status:  http.StatusTooManyRequests,
		Message: "too many requests",
	}
	rec := httptest.NewRecorder()
	srv, _ := newLoggingServer(t, config.LoggingConfig{})
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	srv.writeAnthropicIngressProviderError(rec, req, upstreamErr)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d want %d", rec.Code, http.StatusTooManyRequests)
	}

	var envelope anthropic.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode body: %v", err)
	}

	if envelope.Type != "error" {
		t.Fatalf("envelope type=%q want error", envelope.Type)
	}

	if envelope.Error.Type != "rate_limit_error" {
		t.Fatalf("error type=%q want rate_limit_error", envelope.Error.Type)
	}

	if envelope.Error.Message != "too many requests" {
		t.Fatalf("message=%q", envelope.Error.Message)
	}
}

func TestAnthropicLineageTrackerAndBuildWire(t *testing.T) {
	t.Parallel()

	providerReg := adapterprovider.NewRegistry[dispatchContract]()
	providerReg.RegisterRoute(
		anthropic.NewProvider(adapterprovider.Deps{}, anthropic.ProviderOptions{}),
		providerDispatch{},
	)

	server := &Server{
		anthr: anthropic.New(
			nil,
			nil,
			anthropic.Config{
				UserAgent:          "claude-cli/2.1.123",
				SystemPromptPrefix: "You are Claude Code.",
				CCVersion:          "2.1.123",
				CCEntrypoint:       "sdk-cli",
			},
		),
		providerRegistry: providerReg,
		log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	resolved := adapterresolver.ResolvedRequest{
		Provider:        adapterresolver.ProviderAnthropic,
		Model:           "claude-opus-4-7",
		MaxOutputTokens: 4096,
		Thinking:        "adaptive",
		OpenAI: adapteropenai.ChatRequest{
			Model:    "clyde-opus-4-7",
			Metadata: json.RawMessage(`{"cursorConversationId":"conv-lineage-1"}`),
			Messages: []adapteropenai.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"hello"`)},
			},
		},
	}

	first, err := server.prepareAnthropicProviderRequest(
		context.Background(),
		resolved,
		"req-lineage-1",
	)
	if err != nil {
		t.Fatalf("first prepareAnthropicProviderRequest() error = %v", err)
	}

	if first.Request.Thread == nil || first.Request.Thread.Type != anthropic.ThreadTypeCreate ||
		first.Request.Thread.PreviousMessageID != "" {
		t.Fatalf(
			"first Thread = %+v, want type=create empty previous_message_id",
			first.Request.Thread,
		)
	}

	if first.Request.Diagnostics == nil || first.Request.Diagnostics.PreviousMessageID != nil {
		t.Fatalf("first Diagnostics = %+v, want nil previous_message_id", first.Request.Diagnostics)
	}

	if first.Request.DataFlow == nil || len(first.Request.DataFlow.PreviousMessageIDs) != 0 {
		t.Fatalf("first DataFlow = %+v, want empty previous_message_ids", first.Request.DataFlow)
	}

	server.recordAnthropicLineage(context.Background(), resolved.OpenAI, &resolved, "msg_01")

	second, err := server.prepareAnthropicProviderRequest(
		context.Background(),
		resolved,
		"req-lineage-2",
	)
	if err != nil {
		t.Fatalf("second prepareAnthropicProviderRequest() error = %v", err)
	}

	if second.Request.Thread == nil || second.Request.Thread.Type != anthropic.ThreadTypeContinue ||
		second.Request.Thread.PreviousMessageID != "msg_01" {
		t.Fatalf(
			"second Thread = %+v, want type=continue previous_message_id=msg_01",
			second.Request.Thread,
		)
	}

	if second.Request.Diagnostics == nil ||
		second.Request.Diagnostics.PreviousMessageID == nil ||
		*second.Request.Diagnostics.PreviousMessageID != "msg_01" {
		t.Fatalf(
			"second Diagnostics = %+v, want previous_message_id=msg_01",
			second.Request.Diagnostics,
		)
	}

	if second.Request.DataFlow == nil ||
		len(second.Request.DataFlow.PreviousMessageIDs) != 1 ||
		second.Request.DataFlow.PreviousMessageIDs[0] != "msg_01" {
		t.Fatalf(
			"second DataFlow = %+v, want previous_message_ids=[msg_01]",
			second.Request.DataFlow,
		)
	}

	subResolved := resolved
	subResolved.OpenAI.Metadata = json.RawMessage(
		`{"cursorConversationId":"conv-sub-1","subagent":"true"}`,
	)
	subReq, err := server.prepareAnthropicProviderRequest(
		context.Background(),
		subResolved,
		"req-lineage-sub",
	)
	if err != nil {
		t.Fatalf("subagent prepareAnthropicProviderRequest() error = %v", err)
	}

	if subReq.Request.Thread == nil || subReq.Request.Thread.Type != anthropic.ThreadTypeCreate {
		t.Fatalf("subagent Thread = %+v, want type=create", subReq.Request.Thread)
	}

	if subReq.Request.FeatureVector.RequestClass != anthropic.RequestClassSubagent {
		t.Fatalf(
			"subagent RequestClass = %q, want %q",
			subReq.Request.FeatureVector.RequestClass,
			anthropic.RequestClassSubagent,
		)
	}
}

func TestAnthropicLineageTrackerBounds(t *testing.T) {
	t.Parallel()

	tracker := anthropic.NewLineageTracker()

	for i := range anthropic.LineageMaxMessageIDs + 5 {
		tracker.Record("conv-cap", fmt.Sprintf("msg_%02d", i))
	}

	snap, ok := tracker.Lookup("conv-cap")
	if !ok {
		t.Fatal("expected conv-cap to be tracked")
	}

	if len(snap.PreviousMessageIDs) != anthropic.LineageMaxMessageIDs {
		t.Fatalf(
			"len(PreviousMessageIDs) = %d, want %d",
			len(snap.PreviousMessageIDs),
			anthropic.LineageMaxMessageIDs,
		)
	}

	if snap.PreviousMessageID != fmt.Sprintf("msg_%02d", anthropic.LineageMaxMessageIDs+4) {
		t.Fatalf("PreviousMessageID = %q, want latest", snap.PreviousMessageID)
	}

	if snap.PreviousMessageIDs[0] != "msg_05" {
		t.Fatalf("oldest retained message ID = %q, want msg_05", snap.PreviousMessageIDs[0])
	}

	convTracker := anthropic.NewLineageTracker()

	for i := range anthropic.LineageMaxConversations + 3 {
		convTracker.Record(fmt.Sprintf("conv_%04d", i), "msg_1")
	}

	if _, exists := convTracker.Lookup("conv_0000"); exists {
		t.Fatal("expected oldest conversation conv_0000 to be evicted")
	}

	if _, exists := convTracker.Lookup(
		fmt.Sprintf("conv_%04d", anthropic.LineageMaxConversations+2),
	); !exists {
		t.Fatal("expected newest conversation to be retained")
	}
}

func TestAnthropicMessageStartIDRecordedInLineage(t *testing.T) {
	t.Parallel()

	var capturedBodies [][]byte
	turn := 0
	upstream := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			capturedBodies = append(capturedBodies, body)
			turn++

			msgID := fmt.Sprintf("msg_turn_%d", turn)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(
				w,
				"event: message_start\n"+
					`data: {"type":"message_start","message":{"id":"`+msgID+`","type":"message","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`+"\n\n"+
					"event: content_block_start\n"+
					`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`+"\n\n"+
					"event: content_block_delta\n"+
					`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`+"\n\n"+
					"event: content_block_stop\n"+
					`data: {"type":"content_block_stop","index":0}`+"\n\n"+
					"event: message_delta\n"+
					`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`+"\n\n"+
					"event: message_stop\n"+
					`data: {"type":"message_stop"}`+"\n\n",
			)
		}),
	)
	t.Cleanup(upstream.Close)

	cfg := baseConfig()
	cfg.Anthropic.Enabled = true
	cfg.Anthropic.OAuth.MessagesURL = upstream.URL + "/v1/messages"

	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth: func(adapterresolver.ProviderID) adapterprovider.AuthLookup {
				return routingTestAuth{}
			},
			CaptureStore: seedClaudeReplayBaseline(t),
			ReplyStore:   testReplyStore(t),
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New server: %v", err)
	}

	reqBody := `{"model":"clyde-haiku-4.5-medium","metadata":{"cursorConversationId":"conv-lineage-e2e"},"messages":[{"role":"user","content":"turn 1"}]}`

	for i := range 2 {
		req := httptest.NewRequest(
			http.MethodPost,
			"/v1/chat/completions",
			strings.NewReader(reqBody),
		)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("turn %d status = %d, body = %s", i+1, rec.Code, rec.Body.String())
		}
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("captured %d upstream requests, want 2", len(capturedBodies))
	}

	var secondReq anthropic.Request
	if err := json.Unmarshal(capturedBodies[1], &secondReq); err != nil {
		t.Fatalf("unmarshal second upstream request: %v", err)
	}

	if secondReq.Thread == nil || secondReq.Thread.PreviousMessageID != "msg_turn_1" {
		t.Fatalf("second Thread = %+v, want previous_message_id=msg_turn_1", secondReq.Thread)
	}

	if secondReq.DataFlow == nil ||
		len(secondReq.DataFlow.PreviousMessageIDs) != 1 ||
		secondReq.DataFlow.PreviousMessageIDs[0] != "msg_turn_1" {
		t.Fatalf("second DataFlow = %+v, want [msg_turn_1]", secondReq.DataFlow)
	}
}
