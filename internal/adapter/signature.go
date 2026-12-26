package adapter

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/adapter/ingresscontract"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/gklog/correlation"
)

const anonymousResponsesPrefix = "responses:anonymous:"

// Responses clients echo call IDs, names and arguments. They need not echo an
// assistant message or the ID of the response that contained the calls.
func (s *Server) prepareResponsesReplay(
	request *http.Request,
	req *resolver.ResolvedRequest,
) error {
	// The direct adapter uses derived identities to group signature records.
	if req.Cursor.ConversationID == "" &&
		clydeingress.ChatKeySource(req.Correlation) == clydeingress.ChatKeySourceDerived {
		req.Cursor.ConversationID = clydeingress.ChatKey(req.Correlation)
	}

	ctx := request.Context()
	store := s.deps.ReplyStore
	if store.Path == "" {
		return nil
	}

	conversation := responsesConversation(request, req)

	messages := req.OpenAI.Messages
	if replyReplaySkipped(ctx) {
		messages = nil
	}

	for _, group := range responsesCallGroups(messages) {
		digest := responsesToolDigest(group.calls)
		record, found, err := store.FindToolReply(ctx, conversation, digest)
		if err != nil {
			s.log.WarnContext(ctx, "adapter.responses.replay_read_failed", "err", err)

			return fmt.Errorf("read tool reply: %w", err)
		}

		if !found || record.Provider != req.Provider.String() {
			continue
		}

		// An unscoped request must never claim a named thread's reply.
		if conversation == "" &&
			!strings.HasPrefix(record.Reference.ConversationID, anonymousResponsesPrefix) {
			continue
		}

		conversation = record.Reference.ConversationID
		restoreToolSignatures(group.targets, record)
	}

	chatSource := "reply"
	if conversation == "" {
		conversation = anonymousResponsesPrefix + replay.NewID()
		chatSource = clydeingress.ChatKeySourceAnonymousReplay
	}

	req.Correlation = clydeingress.WithChatIdentity(
		req.Correlation,
		conversation,
		chatSource,
		conversation,
		"",
	)

	return nil
}

func responsesConversation(r *http.Request, req *resolver.ResolvedRequest) string {
	for _, id := range []string{
		r.Header.Get("Thread-Id"),
		r.Header.Get("Session-Id"),
		req.Cursor.ConversationID,
	} {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			return "responses:thread:" + trimmed
		}
	}

	return ""
}

func applyResponsesThread(request *http.Request, resolved *resolver.ResolvedRequest) {
	if clydeingress.ChatKeySource(resolved.Correlation) == clydeingress.ChatKeySourceNative {
		return
	}

	conversation := responsesConversation(request, resolved)
	if conversation == "" {
		return
	}

	resolved.Correlation = clydeingress.WithChatIdentity(
		resolved.Correlation,
		conversation,
		clydeingress.ChatKeySourceNative,
		conversation,
		"",
	)
}

func (s *Server) applyResponsesCursorIdentity(
	ctx context.Context,
	request *http.Request,
	corr correlation.Context,
	req ChatRequest,
	resolved *resolver.ResolvedRequest,
) (context.Context, *http.Request, correlation.Context) {
	headerIngress := s.ingress.TranslateHeaders(request.Header)
	if headerIngress.ConversationID != "" && clydeingress.ChatKey(corr) == "" {
		corr = clydeingress.WithChatIdentity(
			corr,
			headerIngress.ConversationID,
			"native",
			headerIngress.ConversationID,
			"",
		)
	}

	corr = corr.WithIdentityAttributes(s.ingress.CorrelationAttrs(headerIngress)...)
	bodyIngress := s.ingress.Translate(ingresscontract.ChatRequestPrimitive{Body: req})
	corr = corr.WithIdentityAttributes(s.ingress.CorrelationAttrs(bodyIngress)...)

	identity := s.ingress.ResolveIdentity(
		corr,
		bodyIngress,
		ingresscontract.ChatRequestPrimitive{Body: req},
	)
	corr = clydeingress.WithChatKey(corr, identity.ChatKey)
	if identity.ChatKeySource != "" || identity.ChatRootKey != "" || identity.ChatBranchKey != "" {
		corr = clydeingress.WithChatIdentity(
			corr,
			clydeingress.ChatKey(corr),
			identity.ChatKeySource,
			identity.ChatRootKey,
			identity.ChatBranchKey,
		)
	}

	if headerIngress.ConversationID != "" {
		resolved.Cursor.ConversationID = headerIngress.ConversationID
	} else if resolved.Cursor.ConversationID == "" && clydeingress.ChatKeySource(
		corr,
	) == clydeingress.ChatKeySourceNative {
		resolved.Cursor.ConversationID = clydeingress.ChatKey(corr)
	}

	if resolved.Cursor.RequestID == "" && headerIngress.RequestID != "" {
		resolved.Cursor.RequestID = headerIngress.RequestID
	}

	resolved.Correlation = corr
	ctx = correlation.WithContext(ctx, corr)

	return ctx, request.WithContext(ctx), corr
}

type responsesCallGroup struct {
	calls   []openai.ToolCall
	targets map[string]*ChatMessage
}

func responsesCallGroups(messages []ChatMessage) []responsesCallGroup {
	var groups []responsesCallGroup
	positions := make(map[string]int)

	for messageIndex, message := range messages {
		for _, call := range message.ToolCalls {
			base := openai.ResponsesCallBase(call.ID)
			if base == "" {
				continue
			}

			index, exists := positions[base]
			if !exists {
				index = len(groups)
				positions[base] = index
				groups = append(
					groups,
					responsesCallGroup{calls: nil, targets: make(map[string]*ChatMessage)},
				)
			}

			group := &groups[index]
			group.calls = append(group.calls, call)
			group.targets[call.ID] = &messages[messageIndex]
		}
	}

	return groups
}

// Separate Responses lookups from Cursor replies in the shared store.
func responsesToolDigest(calls []openai.ToolCall) string {
	return "responses:" + replay.ToolFingerprint(calls)
}

type responsesReplayWriter struct {
	provider.EventWriter

	log        *slog.Logger
	deltas     []render.Event
	signatures []render.SyntheticPart
}

func (w *responsesReplayWriter) WriteEvent(event render.Event) error {
	switch value := event.(type) {
	case render.ToolCallDelta:
		w.deltas = append(w.deltas, value)
	case render.ReplayMetadata:
		if value.Part.Kind == render.SyntheticToolSignature {
			w.signatures = append(w.signatures, value.Part)

			return nil
		}
	}

	if err := w.EventWriter.WriteEvent(event); err != nil {
		if w.log != nil {
			w.log.Warn(
				"adapter.responses.event_write_failed",
				"event_type",
				fmt.Sprintf("%T", event),
			)
		}

		return fmt.Errorf("write Responses event: %w", err)
	}

	return nil
}

func (w *responsesReplayWriter) streamCommitted() bool {
	if w == nil {
		return false
	}

	return writerCommitted(w.EventWriter)
}

func (w *responsesReplayWriter) resetForRetry() {
	if w == nil {
		return
	}

	w.deltas = nil
	w.signatures = nil
	resetWriterForRetry(w.EventWriter)
}

// Save signatures before either writer publishes the completed call.
func (s *Server) executeResponsesWithReplay(
	ctx context.Context,
	req resolver.ResolvedRequest,
	backend provider.Provider,
	writer provider.EventWriter,
) (provider.Result, error) {
	var capture responsesReplayWriter
	capture.EventWriter = writer
	capture.log = s.log
	result, err := backend.Execute(ctx, req, &capture)
	if err != nil {
		s.log.WarnContext(ctx, "adapter.responses.replay_failed", "request_id", req.RequestID)

		return result, fmt.Errorf("execute tool replay: %w", err)
	}

	if len(capture.signatures) == 0 {
		return result, nil
	}

	base := responsesItemBase(responsesResponseID(req.RequestID))
	calls := render.CollectMessage(capture.deltas).ToolCalls

	public := make(map[string]string, len(calls))
	for i, call := range calls {
		calls[i].ID = openai.ResponsesCallID(base, call)
		public[call.ID] = calls[i].ID
	}

	record := replay.Record{
		Reference: replay.Reference{
			ConversationID: clydeingress.ChatKey(req.Correlation),
			ReplyID:        replay.NewID(),
		},
		Provider:      req.Provider.String(),
		Digest:        replay.ToolFingerprint(calls),
		VisibleDigest: replay.TextFingerprint(""),
		ToolDigest:    responsesToolDigest(calls),
		Blocks:        make([]replay.Block, 0, len(capture.signatures)),
	}
	for _, part := range capture.signatures {
		part.Ref = public[part.Ref]
		if part.Ref == "" {
			return result, adapterErrInternal("unmatched tool signature", nil)
		}

		record.Blocks = append(record.Blocks, replay.Block{Start: 0, End: 0, Part: part})
	}

	if err := s.deps.ReplyStore.Save(ctx, record); err != nil {
		return result, adapterErrInternal("could not save tool signatures", err)
	}

	return result, nil
}
