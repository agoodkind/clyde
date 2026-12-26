package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/adapter/content"
	"goodkind.io/clyde/internal/adapter/ingresscontract"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/clydeingress"
)

var errForwardedMessageCount = errors.New("forwarded chat message count changed")

// marshalForwardedChatHistory applies the processed assistant content
// to raw chat requests while preserving passthrough extension fields.
func (s *Server) marshalForwardedChatHistory(
	ctx context.Context,
	body []byte,
	req ChatRequest,
) ([]byte, error) {
	var raw passthroughOverrideRequest
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, s.forwardedHistoryError(ctx, "decode request", err)
	}

	var messages []json.RawMessage
	if len(raw["messages"]) == 0 {
		return body, nil
	}

	if err := json.Unmarshal(raw["messages"], &messages); err != nil {
		return nil, s.forwardedHistoryError(ctx, "decode messages", err)
	}

	if len(messages) != len(req.Messages) {
		return nil, errForwardedMessageCount
	}

	for index, message := range req.Messages {
		if message.ReplayParts == nil {
			continue
		}

		var fields map[string]json.RawMessage
		if err := json.Unmarshal(messages[index], &fields); err != nil {
			return nil, s.forwardedHistoryError(ctx, "decode assistant message", err)
		}

		fields["content"] = message.Content
		encoded, err := json.Marshal(fields)
		if err != nil {
			return nil, s.forwardedHistoryError(ctx, "encode assistant message", err)
		}

		messages[index] = encoded
	}

	var err error
	raw["messages"], err = json.Marshal(messages)
	if err != nil {
		return nil, s.forwardedHistoryError(ctx, "encode messages", err)
	}

	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, s.forwardedHistoryError(ctx, "encode request", err)
	}

	return encoded, nil
}

func (s *Server) forwardedHistoryError(ctx context.Context, operation string, err error) error {
	s.log.WarnContext(ctx, "adapter.chat.forwarded_history.failed", "operation", operation)

	return fmt.Errorf("prepare forwarded chat history: %s: %w", operation, err)
}

type replyReplayIngress interface {
	PrepareReplay(
		ctx context.Context,
		log *slog.Logger,
		store replay.Store,
		nativeID string,
		req *ChatRequest,
	) (replay.Reference, error)
}

type pendingReply struct {
	ref        replay.Reference
	store      replay.Store
	chatSource string
}

type pendingReplyKey struct{}

type skipReplyReplayKey struct{}

func withoutReplyReplay(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipReplyReplayKey{}, true)
}

func replyReplaySkipped(ctx context.Context) bool {
	skipped, _ := ctx.Value(skipReplyReplayKey{}).(bool)

	return skipped
}

func currentReply(ctx context.Context) *pendingReply {
	reply, _ := ctx.Value(pendingReplyKey{}).(*pendingReply)

	return reply
}

func applyReplayIdentity(ctx context.Context, resolved *resolver.ResolvedRequest) {
	reply := currentReply(ctx)
	if reply == nil {
		return
	}

	if reply.chatSource == clydeingress.ChatKeySourceNative {
		resolved.Cursor.ConversationID = reply.ref.ConversationID

		return
	}

	if clydeingress.ChatKeySource(resolved.Correlation) != clydeingress.ChatKeySourceNative {
		conversation := reply.ref.ConversationID
		resolved.Correlation = clydeingress.WithChatIdentity(
			resolved.Correlation,
			conversation,
			reply.chatSource,
			conversation,
			"",
		)
	}
}

const openAIReplayConversationPrefix = "openai:"

func (s *Server) prepareGenericAntigravityReplay(
	ctx context.Context,
	req *ChatRequest,
) context.Context {
	if replyReplaySkipped(ctx) || currentReply(ctx) != nil ||
		!listenerFollowsDocumentedContract(ctx) {
		return ctx
	}

	store := s.deps.ReplyStore
	if store.Path == "" {
		return ctx
	}

	conversation := ""

	for index := range req.Messages {
		message := &req.Messages[index]
		if message.Role != string(content.RoleAssistant) {
			continue
		}

		if ref := s.restoreGenericAntigravityReply(ctx, store, conversation, message); ref != "" {
			conversation = ref
		}
	}

	chatSource := "reply"
	if conversation == "" {
		conversation = openAIReplayConversationPrefix + replay.NewID()
		chatSource = clydeingress.ChatKeySourceAnonymousReplay
	}

	ref := replay.Reference{ConversationID: conversation, ReplyID: replay.NewID()}

	return context.WithValue(
		ctx,
		pendingReplyKey{},
		&pendingReply{
			ref:        ref,
			store:      store,
			chatSource: chatSource,
		},
	)
}

func (s *Server) restoreGenericAntigravityReply(
	ctx context.Context,
	store replay.Store,
	conversation string,
	message *ChatMessage,
) string {
	var text string
	if err := json.Unmarshal(message.Content, &text); err != nil {
		return ""
	}

	visible, ref, found := replay.StripReference(text)
	if !found || !strings.HasPrefix(ref.ConversationID, openAIReplayConversationPrefix) {
		return ""
	}

	encoded, err := json.Marshal(visible)
	if err != nil {
		return ""
	}

	message.Content = encoded
	if conversation != "" && ref.ConversationID != conversation {
		return ""
	}

	record, found, err := store.Load(ctx, ref)
	if err != nil {
		s.log.WarnContext(ctx, "adapter.antigravity.replay_read_failed", "err", err)

		return ""
	}

	if !found || record.Provider != BackendAntigravity.String() ||
		record.Digest != replay.Fingerprint(visible, message.ToolCalls) {
		return ""
	}

	targets := make(map[string]*ChatMessage, len(message.ToolCalls))
	for _, call := range message.ToolCalls {
		targets[call.ID] = message
	}

	restoreToolSignatures(targets, record)

	return ref.ConversationID
}

func restoreToolSignatures(targets map[string]*ChatMessage, record replay.Record) {
	for _, block := range record.Blocks {
		message := targets[block.Part.Ref]
		if message != nil && block.Part.Kind == render.SyntheticToolSignature {
			message.ReplayParts = append(message.ReplayParts, block.Part)
		}
	}
}

func (s *Server) prepareReplyReplay(
	ctx context.Context,
	request *http.Request,
	ingress ingresscontract.IngressContract,
	ingressCtx ingresscontract.IngressContext,
	req *ChatRequest,
) (context.Context, error) {
	if replyReplaySkipped(ctx) ||
		ingressLabelFromContext(ctx) != string(ingresscontract.IngressFamilyCursor) {
		return ctx, nil
	}

	history, ok := ingress.(replyReplayIngress)
	if !ok {
		return ctx, adapterErrInternal("reply replay requires an ingress contract", nil)
	}

	nativeID := ingress.TranslateHeaders(request.Header).ConversationID
	if nativeID == "" {
		nativeID = ingressCtx.ConversationID
	}

	store := s.deps.ReplyStore
	if store.Path == "" {
		return ctx, adapterErrInternal("reply replay requires a database path", nil)
	}

	ref, err := history.PrepareReplay(ctx, s.log, store, nativeID, req)
	if err != nil {
		return ctx, adapterErrInternal("could not prepare reply replay", err)
	}

	chatSource := clydeingress.ChatKeySourceAnonymousReplay
	if nativeID != "" {
		chatSource = clydeingress.ChatKeySourceNative
	}

	return context.WithValue(
		ctx,
		pendingReplyKey{},
		&pendingReply{
			ref:        ref,
			store:      store,
			chatSource: chatSource,
		},
	), nil
}
