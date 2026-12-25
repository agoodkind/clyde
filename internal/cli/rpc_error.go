package cli

import (
	"errors"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type grpcStatusError interface {
	error
	GRPCStatus() *status.Status
}

// FormatUserError formats an error for terminal or MCP output without exposing
// raw gRPC wire strings.
//
// When err wraps a gRPC status error, FormatUserError replaces the raw
// "rpc error: code = ... desc = ..." substring with the server message or a
// plain code label while preserving any outer operation prefix.
//
// Example output:
//
//	search conversations: search backend milvus: conversation search is unavailable
func FormatUserError(err error) string {
	if err == nil {
		return ""
	}

	text := err.Error()
	if !strings.Contains(text, "rpc error:") {
		return text
	}

	statusErr, ok := errors.AsType[grpcStatusError](err)
	if !ok {
		return text
	}

	rpcStatus := statusErr.GRPCStatus()
	clean := strings.TrimSpace(rpcStatus.Message())
	if clean == "" {
		clean = humanRPCCode(rpcStatus.Code())
	}

	raw := rpcStatus.Err().Error()
	if raw != "" && strings.Contains(text, raw) {
		return strings.ReplaceAll(text, raw, clean)
	}

	return clean
}

func humanRPCCode(code codes.Code) string {
	switch code {
	case codes.Canceled:
		return "canceled"
	case codes.InvalidArgument:
		return "invalid argument"
	case codes.DeadlineExceeded:
		return "timed out"
	case codes.NotFound:
		return "not found"
	case codes.AlreadyExists:
		return "already exists"
	case codes.PermissionDenied:
		return "permission denied"
	case codes.ResourceExhausted:
		return "resource exhausted"
	case codes.FailedPrecondition:
		return "precondition failed"
	case codes.Aborted:
		return "aborted"
	case codes.OutOfRange:
		return "out of range"
	case codes.Unimplemented:
		return "not implemented"
	case codes.Internal:
		return "internal error"
	case codes.Unavailable:
		return "service unavailable"
	case codes.DataLoss:
		return "data loss"
	case codes.Unauthenticated:
		return "unauthenticated"
	case codes.OK, codes.Unknown:
		return "unexpected error"
	default:
		return "unexpected error"
	}
}
