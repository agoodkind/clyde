package codex

import (
	"bytes"
	"context"
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
)

// MatchNativeResponses recognizes a native request before projection.
//
// An authenticated client may submit only a compaction checkpoint.
//
// Results:
//   - native: whether the supplied turn metadata is valid.
//   - standalone: whether the request can omit ordinary chat messages.
func (*TrackedProvider) MatchNativeResponses(header http.Header, decoded []byte) (bool, bool) {
	var raw RawResponsesRequest
	raw.Header = header
	raw.Body = decoded
	if !raw.HasValidTurnMetadata() {
		return false, false
	}

	return true, IsRawResponsesV1CompactionRequest(raw) ||
		HasRawResponsesNativeContinuationItem(raw)
}

func nativeRequest(req provider.NativeRequest) RawResponsesRequest {
	resolved := req.Resolved

	return RawResponsesRequest{
		Body:        req.Wire,
		Header:      req.Header.Clone(),
		RequestID:   resolved.RequestID,
		Correlation: resolved.Correlation,
		Stream:      resolved.Responses.Stream != nil && *resolved.Responses.Stream,
	}
}

func rewriteNativeRequest(req provider.NativeRequest) (RawResponsesRequest, []byte, error) {
	raw := nativeRequest(req)
	changed := req.Resolved.Model != req.Resolved.Responses.Model
	if !changed && !req.DisableStore {
		return raw, req.Decoded, nil
	}

	raw.Body = req.Decoded
	var err error
	if changed {
		raw, err = raw.MarshalWithModel(req.Resolved.Model)
		if err != nil {
			return raw, nil, invalidNativeRequest(err.Error())
		}
	}

	if req.DisableStore {
		raw, err = raw.DisableStore()
		if err != nil {
			return raw, nil, invalidNativeRequest(err.Error())
		}
	}

	decoded := raw.Body
	encoded, ok := openai.EncodeResponsesBody(decoded, raw.Header.Get("Content-Encoding"))
	if !ok {
		return raw, nil, invalidNativeRequest("failed to encode resolved Responses request")
	}

	raw.Body = encoded

	return raw, decoded, nil
}

func invalidNativeRequest(message string) error {
	return &UpstreamStatusError{Status: http.StatusBadRequest, Snippet: message, RetryAfter: ""}
}

// ServeNativeResponses forwards a request and applies compaction.
//
// The adapter reports whether the caller received the complete reply.
// Codex commits recovery state only after successful delivery.
//
// Results:
//   - error: any failure to prepare or open the request.
func (p *TrackedProvider) ServeNativeResponses(
	ctx context.Context,
	req provider.NativeRequest,
	deliver func(provider.NativeResponse) bool,
) error {
	var exchange provider.NativeResponse
	raw, decoded, err := rewriteNativeRequest(req)
	if err != nil {
		return err
	}

	raw, transformer, plan, recovery := prepareCompaction(raw, decoded, p.Splitter(), p.Recovery)
	egress, release := p.TrackNative(ctx, raw.RequestID)
	response, err := p.OpenRawResponses(egress, raw)
	if err != nil {
		if recovery != nil {
			recovery.ReleaseRecovery()
		}

		release("codex.raw_responses.failed")

		return err
	}

	defer release("codex.raw_responses.done")
	defer func() { _ = response.Body.Close() }()
	ok := response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices
	stream := strings.Contains(
		strings.ToLower(response.Header.Get("Content-Type")),
		"text/event-stream",
	) ||
		(raw.Stream && ok)
	if transformer != nil {
		response = openai.TransformResponse(response, transformer, stream)
	}

	if plan != nil {
		response = ObserveRawResponsesCompactionV2Response(response, *plan, p.Recovery)
	}

	final := NewRawResponsesCompactionV2FinalAnswerTransformer(raw, recovery)
	if final != nil {
		response = openai.TransformResponse(response, final, stream)
	}

	exchange.HTTP = response
	exchange.Stream = stream
	exchange.Failure = func(snippet string) error {
		return &UpstreamStatusError{
			Status:     response.StatusCode,
			Snippet:    snippet,
			RetryAfter: response.Header.Get("Retry-After"),
		}
	}
	success := deliver(exchange)
	if plan != nil {
		if success {
			ArmRawResponsesCompactionV2Response(response)
		} else {
			ReleaseRawResponsesCompactionV2Response(response)
		}
	}

	if recovery != nil {
		if success && final != nil && final.DidMutateResponse() {
			recovery.CompleteRecovery()
		} else {
			recovery.ReleaseRecovery()
		}
	}

	return nil
}

func prepareCompaction(
	raw RawResponsesRequest,
	decodedBody []byte,
	splitter CompactionSplitter,
	registry *RawResponsesCompactionV2Registry,
) (
	RawResponsesRequest,
	*RawResponsesCompactionTransformer,
	*RawResponsesCompactionV2Plan,
	*RawResponsesCompactionV2Recovery,
) {
	decodedRaw := raw
	decodedRaw.Body = decodedBody
	if DetectRawResponsesCompactionProtocol(decodedRaw.Header) == RawResponsesCompactionV2 {
		transformed, plan := prepareCompactionV2(raw, decodedRaw, decodedBody, splitter)

		return transformed, nil, plan, nil
	}

	injected, recovery, changed := InjectRawResponsesCompactionV2Recovery(decodedRaw, registry)
	if changed {
		forwardBody, ok := openai.EncodeResponsesBody(
			injected.Body,
			raw.Header.Get("Content-Encoding"),
		)
		if !ok {
			recovery.ReleaseRecovery()

			return raw, nil, nil, nil
		}

		injected.Body = forwardBody

		return injected, nil, nil, recovery
	}

	transformed, transformer := PrepareRawResponsesCompaction(decodedRaw, splitter)
	if transformer == nil {
		return raw, nil, nil, nil
	}

	forwardBody, ok := openai.EncodeResponsesBody(
		transformed.Body,
		raw.Header.Get("Content-Encoding"),
	)
	if !ok {
		return raw, nil, nil, nil
	}

	transformed.Body = forwardBody

	return transformed, transformer, nil, nil
}

func prepareCompactionV2(
	raw RawResponsesRequest,
	decodedRaw RawResponsesRequest,
	decodedBody []byte,
	splitter CompactionSplitter,
) (RawResponsesRequest, *RawResponsesCompactionV2Plan) {
	plan, planned := PlanRawResponsesCompactionV2(decodedRaw, splitter)
	if !planned {
		return raw, nil
	}

	if bytes.Equal(plan.Request.Body, decodedBody) {
		plan.Request.Body = raw.Body

		return plan.Request, &plan
	}

	forwardBody, ok := openai.EncodeResponsesBody(
		plan.Request.Body,
		raw.Header.Get("Content-Encoding"),
	)
	if !ok {
		return raw, nil
	}

	plan.Request.Body = forwardBody

	return plan.Request, &plan
}
