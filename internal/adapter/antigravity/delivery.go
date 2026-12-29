package antigravity

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/replay"
)

const rootAgentPath = "/root"

// A task path identifies an agent only within one root conversation.
func (source replySource) address(path string) string {
	return "antigravity:address:" + replay.TextFingerprint(
		strings.Join(
			[]string{
				source.profile,
				source.project,
				source.root,
				path,
			},
			"\x00",
		),
	)
}

func (source replySource) delivery(sender string, message *openai.AgentDelivery) string {
	return "antigravity:delivery:" + replay.TextFingerprint(
		strings.Join(
			[]string{
				source.profile,
				source.project,
				source.root,
				sender,
				message.Recipient,
				string(message.Kind),
				message.Payload,
			},
			"\x00",
		),
	)
}

func (p *Provider) rememberSource(ctx context.Context, scope, id string) {
	digest := replay.TextFingerprint(scope)
	record := replay.Record{
		Reference:     replay.Reference{ConversationID: scope, ReplyID: id},
		Provider:      p.ID().String(),
		Digest:        digest,
		VisibleDigest: digest,
		ToolDigest:    "",
		Blocks:        nil,
	}
	if err := p.replies.Save(ctx, record); err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.source_save_failed", "err", err)
	}
}

func (p *Provider) generationSource(ctx context.Context, envelope *CodeAssistEnvelope) replySource {
	labels := envelope.Request.Labels

	return replySource{
		profile: string(p.loginProfile(ctx)),
		project: envelope.Project,
		root:    labels.RootCascadeID,
		parent:  labels.ParentCascadeID,
		child:   labels.CascadeID,
	}
}

func (source replySource) author(reports []reportPosition) string {
	if source.child == source.root {
		return rootAgentPath
	}

	if source.parent == "" {
		return ""
	}

	for _, entry := range reports {
		delivery := entry.delivery
		if delivery == nil || delivery.Kind != openai.NewTask {
			continue
		}

		if directChild(delivery.Author, delivery.Recipient) {
			return delivery.Recipient
		}
	}

	return ""
}

func directChild(parent, recipient string) bool {
	name, child := strings.CutPrefix(recipient, parent+"/")

	return child && name != "" && !strings.Contains(name, "/")
}

// Record the call before Codex can start the child and before the parent
// submits another request. The mapper has restored the original tool name.
type deliveryWriter struct {
	provider.EventWriter

	record func(openai.ToolCall)
}

func (p *Provider) trackDeliveries(
	ctx context.Context,
	envelope *CodeAssistEnvelope,
	writer provider.EventWriter,
) *deliveryWriter {
	labels := envelope.Request.Labels
	if writer == nil || p.replies.Path == "" || labels == nil || labels.LastStepIndex == "" {
		return nil
	}

	source := p.generationSource(ctx, envelope)
	author := source.author(envelope.Request.reports)
	if author == "" {
		return nil
	}

	return &deliveryWriter{
		EventWriter: writer,
		record: func(call openai.ToolCall) {
			message, valid := openai.CollaborationTarget(call, author)
			if !valid || call.ID == "" {
				return
			}

			scope := source.delivery(source.child, &message)
			p.rememberSource(ctx, scope, labels.LastStepIndex+":"+replay.TextFingerprint(call.ID))
		},
	}
}

func (w *deliveryWriter) WriteEvent(event render.Event) error {
	if delta, ok := event.(render.ToolCallDelta); ok {
		for _, call := range delta.ToolCalls {
			w.record(call)
		}
	}

	if err := w.EventWriter.WriteEvent(event); err != nil {
		slog.Warn("adapter.antigravity.delivery_write_failed", "err", err)

		return fmt.Errorf("write agent event: %w", err)
	}

	return nil
}
