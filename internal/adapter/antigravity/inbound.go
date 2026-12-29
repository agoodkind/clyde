package antigravity

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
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

	source := p.generationSource(ctx, &envelope)
	step := labels.LastStepIndex

	return func(ctx context.Context, text string) {
		if text == "" {
			return
		}

		p.rememberSource(ctx, source.scope(text), step)
	}
}

func (p *Provider) linkAgentReports(ctx context.Context, envelope *CodeAssistEnvelope) {
	labels := envelope.Request.Labels
	reports := envelope.Request.reports
	if labels == nil || len(reports) == 0 {
		return
	}

	source := p.generationSource(ctx, envelope)
	author := source.author(reports)
	senders := p.deliverySenders(ctx, source, reports, author)

	scopes := make([]string, len(reports))
	for position, entry := range reports {
		if entry.delivery != nil && senders[position] != "" {
			envelope.Request.Contents[entry.index] = deliveryContent(
				entry.delivery,
				senders[position],
			)
		}

		scopes[position] = source.originScope(entry, senders[position], author)
	}

	if p.replies.Path == "" {
		return
	}

	steps, err := p.replies.UniqueReplyIDs(ctx, scopes)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.report_lookup_failed", "err", err)

		return
	}

	edges := make([]string, 0, len(steps))

	for position, entry := range reports {
		step, found := steps[scopes[position]]
		if !found || senders[position] == "" || scopes[position] == "" {
			continue
		}

		number, _, _ := strings.Cut(step, ":")
		index, err := strconv.ParseUint(number, 10, 31)
		if err != nil {
			continue
		}

		// Code Assist records destination=sender@source-step|root.
		edges = append(
			edges,
			fmt.Sprintf("%d=%s@%d|%s", entry.index, senders[position], index, source.root),
		)
	}

	labels.InboundEdges = strings.Join(edges, ",")
}

func (source replySource) originScope(entry reportPosition, sender, recipient string) string {
	if sender == "" {
		return ""
	}

	message := entry.report.Message
	if delivery := entry.delivery; delivery != nil {
		if delivery.Recipient != recipient {
			return ""
		}

		if delivery.Kind != openai.FinalAnswer {
			return source.delivery(sender, delivery)
		}

		message = delivery.Payload
	}

	source.parent = source.child
	source.child = sender

	return source.scope(message)
}

func (p *Provider) deliverySenders(
	ctx context.Context,
	source replySource,
	reports []reportPosition,
	author string,
) []string {
	if p.replies.Path != "" && author != "" && source.parent != "" {
		p.rememberSource(ctx, source.address(author), source.child)
	}

	senders := make([]string, len(reports))
	var scopes []string

	for position, entry := range reports {
		delivery := entry.delivery
		switch {
		case delivery == nil:
			if entry.report.SourceConversation != "" {
				senders[position] = cliUUID(entry.report.SourceConversation)
			}
		case delivery.Author == rootAgentPath:
			senders[position] = source.root
		case delivery.Recipient == author && directChild(delivery.Author, author):
			senders[position] = source.parent
		default:
			scopes = append(scopes, source.address(delivery.Author))
		}
	}

	if len(scopes) == 0 || p.replies.Path == "" {
		return senders
	}

	addresses, err := p.replies.UniqueReplyIDs(ctx, scopes)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.sender_lookup_failed", "err", err)

		return senders
	}

	for position, entry := range reports {
		if senders[position] == "" && entry.delivery != nil {
			senders[position] = addresses[source.address(entry.delivery.Author)]
		}
	}

	return senders
}
