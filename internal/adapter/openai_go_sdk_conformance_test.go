package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/packages/respjson"
	"github.com/openai/openai-go/v4/responses"

	"goodkind.io/clyde/internal/adapter/anthropic"
	anthropicbackend "goodkind.io/clyde/internal/adapter/anthropic/backend"
	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
)

// The official SDK decodes Clyde's responses and stream events in memory.
// The shape checks verify required fields, field types and union variants.

const sdkRequiredTag = "required"

func sdkShapeProblems(value reflect.Value, path string) []string {
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface:
		if value.IsNil() {
			return nil
		}

		return sdkShapeProblems(value.Elem(), path)
	case reflect.Slice, reflect.Array:
		var problems []string

		for index := range value.Len() {
			problems = append(
				problems,
				sdkShapeProblems(value.Index(index), path+"["+strconv.Itoa(index)+"]")...,
			)
		}

		return problems
	case reflect.Struct:
		return sdkStructShapeProblems(value, path)
	default:
		return nil
	}
}

func sdkStructShapeProblems(value reflect.Value, path string) []string {
	if variant := value.MethodByName("AsAny"); variant.IsValid() && variant.Type().NumIn() == 0 &&
		variant.Type().NumOut() == 1 {
		concrete := variant.Call(nil)[0]
		if concrete.IsNil() {
			return []string{path + ": unrecognized union variant"}
		}

		return sdkShapeProblems(concrete, path)
	}

	metadata := value.FieldByName("JSON")
	if !metadata.IsValid() || metadata.Kind() != reflect.Struct {
		return nil
	}

	var problems []string

	valueType := value.Type()
	for index := range valueType.NumField() {
		field := valueType.Field(index)
		if field.Name == "JSON" || !field.IsExported() {
			continue
		}

		presenceValue := metadata.FieldByName(field.Name)
		if !presenceValue.IsValid() {
			continue
		}

		presence, ok := presenceValue.Interface().(respjson.Field)
		if !ok {
			continue
		}

		fieldPath := path + "." + strings.Split(field.Tag.Get("json"), ",")[0]
		raw := presence.Raw()
		required := strings.Contains(field.Tag.Get("api"), sdkRequiredTag)
		switch {
		case raw == respjson.Omitted && required:
			problems = append(problems, fieldPath+": missing required field")
		case raw != respjson.Omitted && raw != respjson.Null && !presence.Valid():
			problems = append(problems, fieldPath+": value does not match the SDK type: "+raw)
		case presence.Valid():
			problems = append(problems, sdkShapeProblems(value.Field(index), fieldPath)...)
		}
	}

	return problems
}

func requireSDKShape[T any](t *testing.T, label string, value T) {
	t.Helper()

	for _, problem := range sdkShapeProblems(reflect.ValueOf(value), label) {
		t.Errorf("%s", problem)
	}
}

type sdkTransport struct {
	handler http.Handler
}

func (transport sdkTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		defer func() { _ = request.Body.Close() }()
	}

	recorder := httptest.NewRecorder()
	transport.handler.ServeHTTP(recorder, request)

	return recorder.Result(), nil
}

func newSDKAdapter(t *testing.T) *Server {
	t.Helper()
	srv := newRoutingAdapter(t, baseConfig(), "https://codex.invalid")
	srv.deps.ReplyStore = testReplyStore(t)
	srv.httpClient.Transport = sdkTransport{handler: http.NotFoundHandler()}

	return srv
}

func sdkHandler(srv *Server, listener string) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		ctx := context.WithValue(request.Context(), ingressLabelKey{}, listener)
		srv.mux.ServeHTTP(writer, request.WithContext(ctx))
	})
}

func newConformanceSDKClient(srv *Server, listener string) openai.Client {
	transport := sdkTransport{handler: sdkHandler(srv, listener)}

	return openai.NewClient(
		option.WithBaseURL("https://clyde.invalid/v1/"),
		option.WithAPIKey("clyde-conformance"),
		option.WithMaxRetries(0),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
}

func requireSDKError(t *testing.T, label string, err error, wantStatus int, wantParam string) {
	t.Helper()
	var apiErr *openai.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("%s: error %v is not an SDK API error", label, err)
	}

	if apiErr.StatusCode != wantStatus || apiErr.Param != wantParam {
		t.Errorf(
			"%s: status %d param %q, want %d %q",
			label,
			apiErr.StatusCode,
			apiErr.Param,
			wantStatus,
			wantParam,
		)
	}

	requireSDKShape(t, label, *apiErr)
}

func TestOpenAIGoSDKConformanceCodexProvider(t *testing.T) {
	upstream := &conformanceUpstream{
		requests: make(chan adaptercodex.HTTPTransportRequest, 64),
		reply: func(writer http.ResponseWriter) {
			writer.Header().Set("Content-Type", "text/event-stream")
			_, _ = writer.Write([]byte(codexReasoningSSEBody()))
		},
	}

	srv := newSDKAdapter(t)
	srv.httpClient.Transport = sdkTransport{handler: upstream.handler(t)}

	for _, listener := range []string{"openai", "cursor"} {
		checkCodexSDK(t, newConformanceSDKClient(srv, listener), listener == "cursor")
	}
}

func checkCodexSDK(t *testing.T, client openai.Client, cursor bool) {
	t.Helper()
	ctx := context.Background()

	models, err := client.Models.List(ctx)
	if err != nil {
		t.Fatalf("models list: %v", err)
	}

	requireSDKShape(t, "models.list", *models)
	model, err := client.Models.Get(ctx, "gpt-anthropic-alias")
	if err != nil {
		t.Fatalf("models get: %v", err)
	}

	requireSDKShape(t, "models.get", *model)
	_, err = client.Models.Get(ctx, "does-not-exist")
	missingStatus := http.StatusNotFound
	if cursor {
		missingStatus = http.StatusBadRequest
	}

	requireSDKError(t, "models.get missing", err, missingStatus, "model")

	chatParams := openai.ChatCompletionNewParams{
		Model:    "gpt-future",
		Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
	}
	chat, err := client.Chat.Completions.New(ctx, chatParams)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}

	requireSDKShape(t, "chat.completion", *chat)
	chatParams.StreamOptions = openai.ChatCompletionStreamOptionsParam{
		IncludeUsage: openai.Bool(true),
	}

	chatStream := client.Chat.Completions.NewStreaming(ctx, chatParams)
	defer func() { _ = chatStream.Close() }()

	for chatStream.Next() {
		requireSDKShape(t, "chat.completion.chunk", chatStream.Current())
	}

	if err := chatStream.Err(); err != nil {
		t.Fatalf("chat stream: %v", err)
	}

	if !cursor {
		rejectedParams := openai.ChatCompletionNewParams{
			Model:       "gpt-future",
			Messages:    []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
			Temperature: openai.Float(0.2),
		}
		_, err = client.Chat.Completions.New(ctx, rejectedParams)
		requireSDKError(
			t,
			"chat unsupported temperature",
			err,
			http.StatusBadRequest,
			"temperature",
		)
	}

	responseParams := responses.ResponseNewParams{
		Model: "gpt-future",
		Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("hi")},
	}
	response, err := client.Responses.New(ctx, responseParams)
	if err != nil {
		t.Fatalf("responses: %v", err)
	}

	requireSDKShape(t, "response", *response)

	responseStream := client.Responses.NewStreaming(ctx, responseParams)
	defer func() { _ = responseStream.Close() }()

	for responseStream.Next() {
		event := responseStream.Current()
		requireSDKShape(t, "response stream "+event.Type, event)
	}

	if err := responseStream.Err(); err != nil {
		t.Fatalf("responses stream: %v", err)
	}

	completionParams := openai.CompletionNewParams{
		Model:  "gpt-future",
		Prompt: openai.CompletionNewParamsPromptUnion{OfString: openai.String("hi")},
	}
	completion, err := client.Completions.New(ctx, completionParams)
	if err != nil {
		t.Fatalf("completions: %v", err)
	}

	requireSDKShape(t, "text_completion", *completion)

	completionStream := client.Completions.NewStreaming(ctx, completionParams)
	defer func() { _ = completionStream.Close() }()

	for completionStream.Next() {
		requireSDKShape(t, "text_completion chunk", completionStream.Current())
	}

	if err := completionStream.Err(); err != nil {
		t.Fatalf("completions stream: %v", err)
	}
}

// The Anthropic provider in this server returns usage from
// UsageFromAnthropic without a network request.
func newAnthropicSDKAdapter(t *testing.T, usage anthropic.Usage) *Server {
	t.Helper()
	srv := newSDKAdapter(t)
	srv.anthropicProvider = anthropic.NewProvider(
		adapterprovider.Deps{},
		anthropic.ProviderOptions{
			Prepare: func(
				_ context.Context,
				req adapterresolver.ResolvedRequest,
				requestID string,
			) (
				anthropic.PreparedRequest,
				error,
			) {
				resolved := req
				return anthropic.PreparedRequest{RequestID: requestID, Resolved: &resolved}, nil
			},
			ExecutePrepared: func(
				_ context.Context,
				_ anthropic.PreparedRequest,
				_ adapterprovider.EventWriter,
			) (
				adapterprovider.Result,
				error,
			) {
				reported := anthropicbackend.UsageFromAnthropic(usage)
				response := &adapteropenai.ChatResponse{
					ID:     "chatcmpl-anthropic-conformance",
					Object: "chat.completion",
					Model:  "claude-future",
					Choices: []adapteropenai.ChatChoice{
						{
							Index: 0,
							Message: adapteropenai.ChatMessage{
								Role:    "assistant",
								Content: json.RawMessage(`"ok"`),
							},
							FinishReason: "stop",
						},
					},
					Usage: &reported,
				}

				return adapterprovider.Result{
					FinalResponse: response,
					FinishReason:  "stop",
					Usage:         reported,
				}, nil
			},
		},
	)
	srv.providerRegistry.Register(srv.anthropicProvider)

	return srv
}

// A captured Anthropic stream reports both cache counts in message_start
// and output_tokens_details.thinking_tokens in message_delta.
// anthropicReportedUsage matches that stream.
func anthropicReportedUsage() anthropic.Usage {
	thinking := 3

	return anthropic.Usage{
		InputTokens:              10,
		OutputTokens:             5,
		CacheCreationInputTokens: 2,
		CacheReadInputTokens:     0,
		CacheCountsReported:      true,
		ThinkingTokens:           &thinking,
	}
}

func TestOpenAIGoSDKConformanceAnthropicProvider(t *testing.T) {
	srv := newAnthropicSDKAdapter(t, anthropicReportedUsage())

	for _, listener := range []string{"openai", "cursor"} {
		checkAnthropicSDK(t, newConformanceSDKClient(srv, listener))
	}
}

func checkAnthropicSDK(t *testing.T, client openai.Client) {
	t.Helper()
	ctx := context.Background()

	chat, err := client.Chat.Completions.New(
		ctx,
		openai.ChatCompletionNewParams{
			Model:    "claude-future",
			Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
		},
	)
	if err != nil {
		t.Fatalf("anthropic chat: %v", err)
	}

	requireSDKShape(t, "anthropic chat.completion", *chat)
	if chat.Usage.CompletionTokensDetails.ReasoningTokens != 3 ||
		chat.Usage.PromptTokensDetails.CachedTokens != 0 {
		t.Errorf(
			"anthropic chat usage details = %s, want reasoning 3 and cached 0",
			chat.Usage.RawJSON(),
		)
	}

	response, err := client.Responses.New(
		ctx,
		responses.ResponseNewParams{
			Model: "claude-future",
			Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("hi")},
		},
	)
	if err != nil {
		t.Fatalf("anthropic responses: %v", err)
	}

	requireSDKShape(t, "anthropic response", *response)
	details := response.Usage
	if details.OutputTokensDetails.ReasoningTokens != 3 ||
		details.InputTokensDetails.CacheWriteTokens != 2 ||
		details.InputTokensDetails.CachedTokens != 0 {
		t.Errorf(
			"anthropic response usage = %s, want reasoning 3, cache write 2, cached 0",
			details.RawJSON(),
		)
	}
}

func TestAnthropicReportedUsagePreservesCursorDetails(t *testing.T) {
	handler := sdkHandler(newAnthropicSDKAdapter(t, anthropicReportedUsage()), "cursor")
	post := func(path, body string) conformanceResponse {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		return conformanceResponse{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
	}

	chat := post(
		"/v1/chat/completions",
		`{"model":"claude-future","messages":[{"role":"user","content":"hi"}]}`,
	)
	if chat.status != http.StatusOK {
		t.Fatalf("cursor chat status = %d; body=%s", chat.status, chat.body)
	}

	chatUsage := string(requireMember(t, decodeJSONObject(t, chat.body), "usage"))
	wantChatUsage := `{"prompt_tokens":12,"completion_tokens":5,"total_tokens":17,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":2},"completion_tokens_details":{"reasoning_tokens":3},"input_tokens":12,"output_tokens":5,"cache_write_tokens":2}`
	if chatUsage != wantChatUsage {
		t.Errorf("cursor chat usage = %s, want %s", chatUsage, wantChatUsage)
	}

	collected := post("/v1/responses", `{"model":"claude-future","input":"hi"}`)
	if collected.status != http.StatusOK {
		t.Fatalf("cursor responses status = %d; body=%s", collected.status, collected.body)
	}

	responsesUsage := string(requireMember(t, decodeJSONObject(t, collected.body), "usage"))
	wantResponsesUsage := `{"input_tokens":12,"output_tokens":5,"total_tokens":17,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":2},"output_tokens_details":{"reasoning_tokens":3}}`
	if responsesUsage != wantResponsesUsage {
		t.Errorf("cursor responses usage = %s, want %s", responsesUsage, wantResponsesUsage)
	}
}

func TestSDKRequestBodyLimit(t *testing.T) {
	srv := newSDKAdapter(t)
	limit := int64(512)
	srv.cfg.MaxChatRequestBodyBytes = &limit

	for _, listener := range []string{"openai", "cursor"} {
		client := newConformanceSDKClient(srv, listener)
		_, err := client.Responses.New(
			t.Context(),
			responses.ResponseNewParams{
				Model: "gpt-future",
				Input: responses.ResponseNewParamsInputUnion{
					OfString: openai.String(strings.Repeat("x", 512)),
				},
			},
			option.WithHeader("X-Codex-Turn-Metadata", "private-workspace"),
		)
		requireSDKError(t, listener, err, http.StatusBadRequest, "body")
		var failure *openai.Error
		if !errors.As(err, &failure) || failure.Code != "invalid_request" ||
			failure.Type != "invalid_request_error" || failure.Message != "Request body exceeds the maximum size of 512 bytes." {
			t.Fatalf("%s: %v", listener, err)
		}

		if failure.Response.Header.Get("X-Request-ID") == "" ||
			strings.Contains(failure.RawJSON(), "private-workspace") {
			t.Fatalf("%s: unexpected diagnostics %s", listener, failure.RawJSON())
		}
	}
}

func antigravityConformanceSSEBody() string {
	return "data: " +
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"thinking","thought":true}]}}]}}` + "\n\n" +
		"data: " +
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":6,"thoughtsTokenCount":7,"cachedContentTokenCount":3,"totalTokenCount":24}}}` + "\n\n"
}

func TestOpenAIGoSDKConformanceAntigravityProvider(t *testing.T) {
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "text/event-stream")
			_, _ = writer.Write([]byte(antigravityConformanceSSEBody()))
		}),
	)

	for _, listener := range []string{"openai", "cursor"} {
		checkAntigravitySDK(t, newConformanceSDKClient(srv, listener), listener == "cursor")
	}
}

func checkAntigravitySDK(t *testing.T, client openai.Client, cursor bool) {
	t.Helper()
	ctx := context.Background()

	chatParams := openai.ChatCompletionNewParams{
		Model:       "gemini-fixture",
		Messages:    []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
		Temperature: openai.Float(1.5),
	}
	chat, err := client.Chat.Completions.New(ctx, chatParams)
	if err != nil {
		t.Fatalf("antigravity chat (cursor=%v): %v", cursor, err)
	}

	requireSDKShape(t, "antigravity chat.completion", *chat)
	if chat.Usage.CompletionTokensDetails.ReasoningTokens != 7 ||
		chat.Usage.PromptTokensDetails.CachedTokens != 3 {
		t.Errorf(
			"antigravity chat usage (cursor=%v) = %s, want reasoning 7 and cached 3",
			cursor,
			chat.Usage.RawJSON(),
		)
	}

	chatParams.StreamOptions = openai.ChatCompletionStreamOptionsParam{
		IncludeUsage: openai.Bool(true),
	}
	chatStream := client.Chat.Completions.NewStreaming(ctx, chatParams)
	defer func() { _ = chatStream.Close() }()

	for chatStream.Next() {
		requireSDKShape(t, "antigravity chat.completion.chunk", chatStream.Current())
	}

	if err := chatStream.Err(); err != nil {
		t.Fatalf("antigravity chat stream (cursor=%v): %v", cursor, err)
	}

	if !cursor {
		rejectedParams := openai.ChatCompletionNewParams{
			Model:    "gemini-fixture",
			Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
			Store:    openai.Bool(true),
		}
		_, err = client.Chat.Completions.New(ctx, rejectedParams)
		requireSDKError(
			t,
			"antigravity chat unsupported store",
			err,
			http.StatusBadRequest,
			"store",
		)
	}

	responseParams := responses.ResponseNewParams{
		Model:       "gemini-fixture",
		Input:       responses.ResponseNewParamsInputUnion{OfString: openai.String("hi")},
		Temperature: openai.Float(1.5),
	}
	response, err := client.Responses.New(ctx, responseParams)
	if err != nil {
		t.Fatalf("antigravity responses (cursor=%v): %v", cursor, err)
	}

	requireSDKShape(t, "antigravity response", *response)
	if response.Usage.OutputTokensDetails.ReasoningTokens != 7 ||
		response.Usage.InputTokensDetails.CachedTokens != 3 {
		t.Errorf(
			"antigravity response usage (cursor=%v) = %s, want reasoning 7 and cached 3",
			cursor,
			response.Usage.RawJSON(),
		)
	}

	responseStream := client.Responses.NewStreaming(ctx, responseParams)
	defer func() { _ = responseStream.Close() }()

	for responseStream.Next() {
		event := responseStream.Current()
		requireSDKShape(t, "antigravity response stream "+event.Type, event)
	}

	if err := responseStream.Err(); err != nil {
		t.Fatalf("antigravity responses stream (cursor=%v): %v", cursor, err)
	}
}
