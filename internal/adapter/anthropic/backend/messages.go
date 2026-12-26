package anthropicbackend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/adapter/anthropic"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
)

// Messages implements the native Messages API and its token count endpoint.
type Messages struct {
	CountOAuth  func(context.Context, string, []byte) (int, int, error)
	Client      *http.Client
	MessagesURL string
	Version     string
}

type messageExecutor interface {
	ExecutePrepared(
		ctx context.Context,
		request anthropic.PreparedRequest,
		writer provider.EventWriter,
	) (provider.Result, error)
}

var errMissingMessages = errors.New("messages is required")

func decodeMessages(body []byte) (anthropic.Request, error) {
	var req anthropic.Request
	if err := json.Unmarshal(body, &req); err != nil {
		return req, &provider.MessageInputError{Cause: err, InvalidJSON: true}
	}

	if len(req.Messages) == 0 {
		return req, &provider.MessageInputError{Cause: errMissingMessages, InvalidJSON: false}
	}

	return req, nil
}

// PrepareMessages builds a native Messages request before the adapter writes
// response headers.
//
// The resolver selects the model and effort. Only this package decodes the
// Messages fields and applies the resulting settings.
//
// Example input
//
//	{"model":"example","messages":[{"role":"user","content":"Hello"}]}
func (Messages) PrepareMessages(
	backend provider.Provider,
	header http.Header,
	body []byte,
	requestID string,
	resolve func(string, string) (resolver.ResolvedRequest, error),
) (provider.NativeExecution, error) {
	var execution provider.NativeExecution
	native, ok := backend.(messageExecutor)
	if !ok {
		return execution, provider.ErrProviderNotRegistered
	}

	req, err := decodeMessages(body)
	if err != nil {
		return execution, err
	}

	effort := ""
	if req.OutputConfig != nil {
		effort = req.OutputConfig.Effort
	}

	resolved, err := resolve(strings.TrimSpace(req.Model), effort)
	if err != nil {
		return execution, err
	}

	req.RequestHeaders = anthropic.ExtractRequestMetadataHeaders(header)
	applyNativeResolution(&req, &resolved)
	var prepared anthropic.PreparedRequest
	prepared.Request = req
	prepared.Resolved = &resolved
	prepared.RequestID = requestID
	prepared.Stream = req.Stream
	prepared.NativeIngress = true
	execution.Resolved = resolved
	execution.Model = req.Model
	execution.Stream = req.Stream
	execution.Run = func(ctx context.Context, writer provider.EventWriter) (provider.Result, error) {
		return native.ExecutePrepared(anthropic.WithRequestID(ctx, requestID), prepared, writer)
	}

	return execution, nil
}

func applyNativeResolution(
	req *anthropic.Request,
	resolved *resolver.ResolvedRequest,
) {
	if req == nil || resolved == nil {
		return
	}

	req.Model = StripContextSuffix(resolved.Model)
	if effort := resolved.ProviderEffort(); effort != "" {
		if req.OutputConfig == nil {
			req.OutputConfig = &anthropic.OutputConfig{Effort: "", Format: nil}
		}

		req.OutputConfig.Effort = effort.String()
	}

	prependNativeInstructions(req, resolved.Instructions)
	ApplyThinkingConfig(req, resolved, req.Model)
	if resolved.MaxOutputTokens > 0 && req.MaxTokens > resolved.MaxOutputTokens {
		req.MaxTokens = resolved.MaxOutputTokens
	}

	req.FeatureVector.ModelID = req.Model
	req.FeatureVector.WireProfile = resolved.WireProfile
}

func prependNativeInstructions(req *anthropic.Request, instructions string) {
	if req == nil {
		return
	}

	instructions = strings.TrimSpace(instructions)
	if instructions == "" {
		return
	}

	if len(req.SystemBlocks) > 0 {
		blocks := make([]anthropic.SystemBlock, 0, len(req.SystemBlocks)+1)
		blocks = append(
			blocks,
			anthropic.SystemBlock{Type: "text", Text: instructions, CacheControl: nil},
		)
		req.SystemBlocks = append(blocks, req.SystemBlocks...)

		return
	}

	if req.System == "" {
		req.System = instructions

		return
	}

	req.System = instructions + "\n\n" + req.System
}

// MessageFailure exposes the status, code and public message for the error
// renderer.
//
// A transport failure without a response status uses the bad gateway status.
//
// Example output
//
//	502, "", "Could not contact the server", true
func (Messages) MessageFailure(err error) (int, string, string, bool) {
	if failure, ok := errors.AsType[*anthropic.ExecuteError](err); ok {
		return failure.Status, failure.Code, failure.Message, true
	}

	failure, ok := anthropic.AsUpstreamError(err)
	if !ok {
		return 0, "", "", false
	}

	status := failure.Status
	if status == 0 {
		status = http.StatusBadGateway
	}

	message := failure.Message
	if message == "" {
		message = failure.Error()
	}

	return status, "", message, true
}
