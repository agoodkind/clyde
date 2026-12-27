package antigravity

import (
	"fmt"
	"log/slog"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
)

// serialToolLimiter enforces parallel_tool_calls: false for Gemini by
// forwarding at most one client tool call and its signature per turn.
type serialToolLimiter struct {
	downstream   provider.EventWriter
	emittedID    string
	emittedName  string
	emittedCount int
}

func newSerialToolLimiter(downstream provider.EventWriter) *serialToolLimiter {
	return &serialToolLimiter{
		downstream:   downstream,
		emittedID:    "",
		emittedName:  "",
		emittedCount: 0,
	}
}

func (l *serialToolLimiter) WriteEvent(event render.Event) error {
	switch typed := event.(type) {
	case render.ToolCallDelta:
		if len(typed.ToolCalls) == 0 {
			return nil
		}

		if l.emittedID == "" {
			first := typed.ToolCalls[0]
			first.Index = 0
			l.emittedID = first.ID
			l.emittedName = first.Function.Name
			l.emittedCount = 1

			if err := l.downstream.WriteEvent(render.ToolCallDelta{
				ToolCalls:        []openai.ToolCall{first},
				NativePatchInput: typed.NativePatchInput,
			}); err != nil {
				slog.Warn("adapter.antigravity.serial_tool_write_failed", "err", err)

				return fmt.Errorf("write serial tool call: %w", err)
			}
		}

		return nil
	case render.ReplayMetadata:
		if typed.Part.Kind == render.SyntheticToolSignature &&
			l.emittedID != "" &&
			typed.Part.Ref != l.emittedID {
			return nil
		}
	}

	if err := l.downstream.WriteEvent(event); err != nil {
		slog.Warn("adapter.antigravity.serial_event_write_failed", "err", err)

		return fmt.Errorf("write serial-limited event: %w", err)
	}

	return nil
}

func (l *serialToolLimiter) Flush() error {
	if err := l.downstream.Flush(); err != nil {
		slog.Warn("adapter.antigravity.serial_flush_failed", "err", err)

		return fmt.Errorf("flush serial-limited stream: %w", err)
	}

	return nil
}

func (l *serialToolLimiter) clampResult(result *provider.Result) {
	if l.emittedCount == 0 || result.ToolCallCount <= 1 {
		return
	}

	result.ToolCallCount = 1
	if l.emittedName != "" {
		result.ToolCallNames = []string{l.emittedName}
	}
}
