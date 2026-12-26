package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"goodkind.io/clyde/internal/adapter/provider"
)

var errBadArguments = errors.New("the model returned invalid streamed function arguments")

type streamedCall struct {
	functionCall

	PartialArgs  []argumentFragment `json:"partialArgs"`
	WillContinue bool               `json:"willContinue"`
}

type argumentFragment struct {
	StringValue *string `json:"stringValue"`
	JSONPath    *string `json:"jsonPath"`
}

type pendingCall struct {
	header streamPart
	args   []byte
}

// Wait for the next part before emitting the call. A name without arguments
// can introduce a call with no parameters or a sequence of fragments.
func (state *streamTranslator) writePart(
	ctx context.Context,
	part streamPart,
	writer provider.EventWriter,
) error {
	call := part.FunctionCall
	if call != nil && call.PartialArgs != nil {
		return state.pending.extend(part)
	}

	if call != nil && (call.Name == "" || call.WillContinue && len(call.Args) > 0) {
		return errBadArguments
	}

	if err := state.flushCall(ctx, writer); err != nil {
		return err
	}

	if call == nil {
		return state.writeCompletePart(ctx, part, writer)
	}

	state.pending.header = part

	return nil
}

func (pending *pendingCall) extend(part streamPart) error {
	call := part.FunctionCall
	original := pending.header.FunctionCall
	if original == nil || original.ID == "" || len(original.Args) > 0 ||
		call.Name != "" || call.ID != "" || len(call.Args) > 0 || call.WillContinue ||
		part.ThoughtSignature != "" || len(call.PartialArgs) == 0 {
		return errBadArguments
	}

	for _, fragment := range call.PartialArgs {
		if fragment.StringValue == nil || fragment.JSONPath != nil ||
			len(*fragment.StringValue) > maxStreamEventBytes-len(pending.args) {
			return errBadArguments
		}

		pending.args = append(pending.args, *fragment.StringValue...)
	}

	if len(pending.args) == 0 {
		return errBadArguments
	}

	return nil
}

func (state *streamTranslator) flushCall(ctx context.Context, writer provider.EventWriter) error {
	pending := state.pending
	if pending.header.FunctionCall == nil {
		return nil
	}

	// A continuation checkpoint can still reference the original header.
	call := *pending.header.FunctionCall
	pending.header.FunctionCall = &call
	if len(pending.args) > 0 {
		call.Args = pending.args
	} else if call.WillContinue {
		return errBadArguments
	}

	if len(call.Args) > 0 {
		args := bytes.TrimSpace(call.Args)
		if len(args) == 0 || args[0] != '{' || !json.Valid(args) {
			return errBadArguments
		}
	}

	var empty pendingCall
	state.pending = empty

	return state.writeCompletePart(ctx, pending.header, writer)
}
