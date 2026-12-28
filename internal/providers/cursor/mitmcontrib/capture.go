package mitmcontrib

import (
	"context"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
	"goodkind.io/gklog/correlation"
)

// DecodeCaptureRequest implements mitm.CaptureDecoder for Cursor BidiAppend
// transport bodies.
func (routeProvider) DecodeCaptureRequest(
	exchange mitm.ExchangeDiagnostic,
) (capture.DecodedBody, bool) {
	return DecodeCaptureRequest(RequestCapture{
		Path:    exchange.Path,
		Headers: exchange.RequestHeader,
		Body:    exchange.DecodedRequestBody,
	})
}

// DiagnoseExchange implements the optional [mitm.ExchangeDiagnostician]
// contract. When the intercepted Cursor request looks like a BidiAppend
// gRPC-Web call, it decodes the typed [BidiAppendDiagnostic] from the
// decoded request body and emits it as a structured slog record on the
// MITM wire concern. The diagnostic rides the cursor wire concern log:
// the shared capture leg is transport-shaped and the BidiAppend
// protobuf decode is a cursor-only diagnostic, so it stays out of the
// shared leg facet. The decode never logs raw prompt bytes; only
// request id, append seqno, and content-length/hash summaries surface.
func (routeProvider) DiagnoseExchange(
	ctx context.Context,
	log *slog.Logger,
	exchange mitm.ExchangeDiagnostic,
) {
	if log == nil {
		return
	}

	if exchange.HookName != "" {
		return
	}

	diag, ok := DiagnoseRequest(
		RequestCapture{
			Path:    exchange.Path,
			Headers: exchange.RequestHeader,
			Body:    exchange.DecodedRequestBody,
		},
		nil,
	)
	if !ok {
		return
	}

	headers := ExtractCaptureHeaders(exchange.RequestHeader)
	traceID, _, hasTraceparent := correlation.ParseTraceparent(headers.Traceparent)
	log.DebugContext(
		ctx,
		"mitm.cursor.bidi_append.diagnostic",
		"component",
		"mitm",
		"concern",
		"providers.mitm.wire",
		"provider",
		ProviderName,
		"host",
		exchange.Host,
		"path",
		exchange.Path,
		"concern_bucket",
		resolveConcernBucket(exchange.Concern),
		"request_id",
		sanitizeHeaderToken(headers.RequestID),
		"original_request_id",
		sanitizeHeaderToken(headers.OriginalRequestID),
		"session_id",
		sanitizeHeaderToken(headers.SessionID),
		"trace_id",
		captureTraceID(traceID, hasTraceparent),
		"bidi_request_id",
		diag.RequestID,
		"bidi_append_seqno",
		diag.AppendSeqno,
		"bidi_decoded_bytes",
		diag.DecodedBytes,
		"bidi_decoded_sha256",
		diag.DecodedSHA256,
		"bidi_payload_bytes",
		diag.PayloadBytes,
		"bidi_payload_sha256",
		diag.PayloadSHA256,
		"bidi_sentinel_found",
		diag.SentinelFound,
		"bidi_sentinel_requested",
		diag.SentinelRequested,
	)
}

func resolveConcernBucket(concern string) string {
	concern = strings.TrimSpace(concern)
	if concern == "" {
		return "unknown"
	}

	return concern
}

func captureTraceID(traceID correlation.TraceID, ok bool) string {
	if !ok {
		return ""
	}

	return string(traceID)
}

const (
	maxDiagnosticHeaderIDLen   = 128
	diagnosticHeaderIDAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz-_."
)

// sanitizeHeaderToken validates and reconstructs a correlation identifier from
// an HTTP header using an explicit character allowlist so arbitrary or
// sensitive header values are not emitted into structured logs.
func sanitizeHeaderToken(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxDiagnosticHeaderIDLen {
		return ""
	}

	out := make([]byte, 0, len(trimmed))
	for i := range len(trimmed) {
		idx := strings.IndexByte(diagnosticHeaderIDAlphabet, trimmed[i])
		if idx < 0 {
			return ""
		}

		out = append(out, diagnosticHeaderIDAlphabet[idx])
	}

	return string(out)
}
