package slogger

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"goodkind.io/lm-semantic-search/activity"
)

// The daemon records each event once after producers redact sensitive values
// and the logger adds correlation fields. CLI commands omit this handler.
type activityHandler struct {
	encoder slog.Handler
	state   *activityState
}

type activityState struct {
	root        string
	mu          sync.Mutex
	buffer      bytes.Buffer
	diagnostics *slog.Logger
}

func newActivityHandler(root string, level slog.Level) slog.Handler {
	state := &activityState{
		root:   root,
		mu:     sync.Mutex{},
		buffer: bytes.Buffer{},
		// Reporting a failed append through the default logger would retry it forever.
		diagnostics: slog.New(slog.NewJSONHandler(os.Stderr, nil)),
	}

	return &activityHandler{
		encoder: slog.NewJSONHandler(
			&state.buffer,
			&slog.HandlerOptions{
				Level:       level,
				ReplaceAttr: redactActivityAttribute,
			},
		),
		state: state,
	}
}

var sensitiveActivityFields = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"set-cookie":          true,
	"x-api-key":           true,
	"api_key":             true,
	"access_token":        true,
	"refresh_token":       true,
	"token":               true,
	"password":            true,
	"client_secret":       true,
	"request_body":        true,
	"response_body":       true,
	"prompt":              true,
}

func redactActivityAttribute(_ []string, attr slog.Attr) slog.Attr {
	key := strings.ToLower(attr.Key)
	if _, drop := transcriptStrippedBodyFields[key]; drop {
		return slog.Attr{}
	}

	if sensitiveActivityFields[key] {
		return slog.String(attr.Key, "[REDACTED]")
	}

	return attr
}

func (h *activityHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.encoder.Enabled(ctx, level)
}

func (h *activityHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &activityHandler{encoder: h.encoder.WithAttrs(attrs), state: h.state}
}

func (h *activityHandler) WithGroup(name string) slog.Handler {
	return &activityHandler{encoder: h.encoder.WithGroup(name), state: h.state}
}

func (h *activityHandler) Handle(ctx context.Context, record slog.Record) error {
	if !h.Enabled(ctx, record.Level) {
		return nil
	}

	state := h.state
	logger := state.diagnostics
	state.mu.Lock()
	defer state.mu.Unlock()
	state.buffer.Reset()
	if err := h.encoder.Handle(ctx, record); err != nil {
		logger.ErrorContext(ctx, "slogger.activity.encode_failed", "err", err)

		return fmt.Errorf("encode daemon activity: %w", err)
	}

	raw := bytes.TrimSuffix(state.buffer.Bytes(), []byte("\n"))
	if err := activity.Append(state.root, record.Time, raw); err != nil {
		logger.ErrorContext(ctx, "slogger.activity.append_failed", "err", err)

		return fmt.Errorf("append daemon activity: %w", err)
	}

	return nil
}
