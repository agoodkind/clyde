package antigravity

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"goodkind.io/clyde/internal/adapter/replay"
)

// A completed child reply identifies a source step only when its text and
// conversation lineage match a single generation in this account.
type replySource struct {
	profile string
	project string
	root    string
	parent  string
	child   string
}

func (source replySource) scope(text string) string {
	key := strings.Join(
		[]string{
			source.profile,
			source.project,
			source.root,
			source.parent,
			source.child,
			text,
		},
		"\x00",
	)

	return "antigravity:report:" + replay.TextFingerprint(key)
}

func (p *Provider) childReplyRecorder(
	ctx context.Context,
	envelope CodeAssistEnvelope,
) func(context.Context, string) {
	labels := envelope.Request.Labels
	if p.replies.Path == "" || labels == nil || labels.ParentCascadeID == "" ||
		labels.CascadeID == "" || labels.LastStepIndex == "" {
		return nil
	}

	source := replySource{
		profile: string(p.loginProfile(ctx)),
		project: envelope.Project,
		root:    labels.RootCascadeID,
		parent:  labels.ParentCascadeID,
		child:   labels.CascadeID,
	}
	step := labels.LastStepIndex

	return func(ctx context.Context, text string) {
		if text == "" {
			return
		}

		digest := replay.TextFingerprint(text)
		record := replay.Record{
			Reference:     replay.Reference{ConversationID: source.scope(text), ReplyID: step},
			Provider:      p.ID().String(),
			Digest:        digest,
			VisibleDigest: digest,
			ToolDigest:    "",
			Blocks:        nil,
		}
		if err := p.replies.Save(ctx, record); err != nil {
			slog.WarnContext(ctx, "adapter.antigravity.report_save_failed", "err", err)
		}
	}
}

func (p *Provider) linkAgentReports(ctx context.Context, envelope *CodeAssistEnvelope) {
	labels := envelope.Request.Labels
	reports := envelope.Request.reports
	if p.replies.Path == "" || labels == nil || len(reports) == 0 {
		return
	}

	source := replySource{
		profile: string(p.loginProfile(ctx)),
		project: envelope.Project,
		root:    labels.RootCascadeID,
		parent:  labels.CascadeID,
		child:   "",
	}

	scopes := make([]string, len(reports))
	for i, entry := range reports {
		source.child = cliUUID(entry.report.SourceConversation)
		scopes[i] = source.scope(entry.report.Message)
	}

	steps, err := p.replies.UniqueReplyIDs(ctx, scopes)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.report_lookup_failed", "err", err)

		return
	}

	edges := make([]string, 0, len(steps))

	for i, entry := range reports {
		step, found := steps[scopes[i]]
		if !found || entry.report.SourceConversation == "" {
			continue
		}

		index, err := strconv.ParseUint(step, 10, 31)
		if err != nil {
			continue
		}

		// Code Assist records destination=sender@source-step|root.
		child := cliUUID(entry.report.SourceConversation)
		edges = append(edges, fmt.Sprintf("%d=%s@%d|%s", entry.index, child, index, source.root))
	}

	labels.InboundEdges = strings.Join(edges, ",")
}
