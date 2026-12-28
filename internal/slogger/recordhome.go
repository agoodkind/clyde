package slogger

import (
	"context"
	"log/slog"
)

// recordHome selects the one file that stores each record. A record with a
// concern belongs to that concern's file. The process log stores the rest.
type recordHome struct {
	processLevel    slog.Level
	processMessages map[string]bool
	concernPolicies map[string]ConcernPolicy
	levelForConcern func(string) slog.Level
}

func newRecordHome(policy SetupPolicy) *recordHome {
	messages := make(map[string]bool, len(policy.ProcessMessages))
	for _, message := range policy.ProcessMessages {
		messages[message] = true
	}

	return &recordHome{
		processLevel:    policy.Level,
		processMessages: messages,
		concernPolicies: policy.ConcernPolicies,
		levelForConcern: routerLevelForConcern(policy.Level, policy.ConcernPolicies),
	}
}

func (home *recordHome) isProcessLog(concern string, record slog.Record) bool {
	if concern == "" || !concernHasFile(home.concernPolicies, concern) {
		return true
	}

	if record.Level < home.levelForConcern(concern) {
		return true
	}

	return home.processMessages[record.Message] && record.Level >= home.processLevel
}

func newHomeHandler(policy SetupPolicy, next slog.Handler, processLog bool) *homeHandler {
	return &homeHandler{
		next:       next,
		home:       newRecordHome(policy),
		processLog: processLog,
		concern:    "",
	}
}

// homeHandler passes a record to its file only when that file is the record's
// home. It reads the concern in the order that the concern router uses.
type homeHandler struct {
	next       slog.Handler
	home       *recordHome
	processLog bool
	concern    string
}

func (h *homeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

// Handle queues the record when this file is its home.
//
// The queue accepts every record, and slog discards the result of a log write.
// Handle therefore does not return an error.
//
// Example of a record that only its concern log stores:
//
//	{"level":"INFO","msg":"adapter.models.listed","concern":"adapter.models.catalog"}
func (h *homeHandler) Handle(ctx context.Context, record slog.Record) error {
	concern := h.concern
	if concern == "" {
		record.Attrs(func(attr slog.Attr) bool {
			if attr.Key != concernAttr {
				return true
			}

			concern = attr.Value.Resolve().String()

			return false
		})
	}

	if h.home.isProcessLog(concern, record) != h.processLog {
		return nil
	}

	_ = h.next.Handle(ctx, record)

	return nil
}

func (h *homeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	clone.next = h.next.WithAttrs(attrs)

	// The concern router also uses the first concern.
	for _, attr := range attrs {
		if clone.concern == "" && attr.Key == concernAttr {
			clone.concern = attr.Value.Resolve().String()
		}
	}

	return &clone
}

func (h *homeHandler) WithGroup(name string) slog.Handler {
	clone := *h
	clone.next = h.next.WithGroup(name)

	return &clone
}
