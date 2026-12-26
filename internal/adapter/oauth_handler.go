package adapter

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/google/uuid"
	"goodkind.io/clyde/internal/adapter/anthropic"
	anthropicbackend "goodkind.io/clyde/internal/adapter/anthropic/backend"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/gklog/correlation"
)

const anthropicRequestClassMain = "main"

var (
	anthropicProcessSessionOnce sync.Once
	anthropicProcessSessionVal  string
)

// anthropicProcessSessionID returns a stable per-daemon-process
// session UUID used as a final fallback for metadata.user_id when
// neither cursorConversationId nor req.User is present.
func anthropicProcessSessionID() string {
	anthropicProcessSessionOnce.Do(func() {
		anthropicProcessSessionVal = uuid.NewString()
	})

	return anthropicProcessSessionVal
}

// buildAnthropicWire maps the OpenAI chat request to a native messages body,
// then applies thinking and effort knobs that are not part of the OpenAI wire
// shape.
func (s *Server) buildAnthropicWire(
	ctx context.Context,
	req ChatRequest,
	resolved *adapterresolver.ResolvedRequest,
	effort string,
	jsonSpec JSONResponseSpec,
	reqID string,
) (anthropic.Request, error) {
	isSubagent := isSubagentRequest(req)
	lineageKey := anthropicLineageConversationKey(ctx, req, resolved)
	var previousMessageID string
	var previousMessageIDs []string
	var threadType string
	emitLineage := false
	if lineageKey != "" {
		emitLineage = true
		if isSubagent {
			threadType = "subagent"
		} else {
			threadType = anthropicRequestClassMain
		}

		if snapshot, ok := s.anthropicLineage.Lookup(lineageKey); ok {
			previousMessageID = snapshot.PreviousMessageID
			previousMessageIDs = snapshot.PreviousMessageIDs
		}
	}

	wire, err := anthropicbackend.BuildRequest(
		ctx,
		req,
		resolved,
		effort,
		anthropicbackend.BuildRequestConfig{
			SystemPromptPrefix:              s.anthr.SystemPromptPrefix(),
			UserAgent:                       s.anthr.UserAgent(),
			CCVersion:                       s.anthr.CCVersion(),
			CCEntrypoint:                    s.anthr.CCEntrypoint(),
			JSONSystemPrompt:                jsonSpec.SystemPrompt(false),
			PromptCachingEnabled:            s.cfg.ClientIdentity.PromptCachingEnabled,
			PromptCacheTTL:                  s.cfg.ClientIdentity.PromptCacheTTL,
			SubagentPromptCacheTTL:          s.cfg.ClientIdentity.SubagentPromptCacheTTL,
			IsSubagent:                      isSubagent,
			PromptCacheScope:                s.cfg.ClientIdentity.PromptCacheScope,
			ToolResultCacheReferenceEnabled: s.cfg.Anthropic.OAuth.ToolResultCacheReferenceEnabled,
			Identity:                        s.anthropicIdentity(ctx, req),
			InboundThinkingMaterialization: adapterrender.MaterializationStrategy(
				s.cfg.Anthropic.Reasoning.ResolvedInboundThinking(),
			),
			PreviousMessageID:  previousMessageID,
			PreviousMessageIDs: previousMessageIDs,
			ThreadType:         threadType,
			EmitLineageFields:  emitLineage,
			Logger:             s.log,
		},
		reqID,
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"adapter.oauth.build_anthropic_wire_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"request_id",
			reqID,
			"err",
			err,
		)

		return anthropic.Request{}, fmt.Errorf("build anthropic wire request: %w", err)
	}

	return wire, nil
}

// anthropicIdentity assembles the metadata.user_id payload claude-cli
// emits. DeviceID is persisted across runs; AccountUUID is resolved
// through the active Anthropic OAuth source for the request context
// (per-profile for named profiles, or Claude config for default).
// SessionID prefers the inbound metadata.cursorConversationId, falls
// back to req.User, then to a per-daemon-process UUID so the field is
// never empty (claude-cli always sends a non-empty session_id).
func (s *Server) anthropicIdentity(ctx context.Context, req ChatRequest) anthropic.Identity {
	id := anthropic.Identity{DeviceID: "", AccountUUID: "", SessionID: ""}
	if dev, err := anthropic.DeviceID(); err == nil {
		id.DeviceID = dev
	}

	if s.anthr != nil {
		if accountUUID, err := s.anthr.AccountID(ctx); err == nil && accountUUID != "" {
			id.AccountUUID = accountUUID
		}
	}

	switch conversation := ingressContextForRequest(req).ConversationID; {
	case conversation != "":
		id.SessionID = conversation
	case req.User != "":
		id.SessionID = req.User
	default:
		id.SessionID = anthropicProcessSessionID()
	}

	return id
}

func isSubagentRequest(req ChatRequest) bool {
	metadata := req.MetadataValues()
	subagent := strings.ToLower(metadata.FirstString("subagent"))
	if subagent == "true" || subagent == "1" {
		return true
	}

	if metadata.FirstString("parent_agent_id", "parentAgentId") != "" {
		return true
	}

	for _, key := range []string{"agent_role", "agent_type"} {
		if strings.Contains(strings.ToLower(metadata.FirstString(key)), "subagent") {
			return true
		}
	}

	return false
}

func (s *Server) scheduleAnthropicKeepAlive(
	ctx context.Context,
	prepared anthropic.PreparedRequest,
	result adapterprovider.Result,
) {
	if s == nil || s.providerRegistry == nil || prepared.Resolved == nil {
		return
	}

	if !hasPromptCacheActivity(result) {
		return
	}

	if clydeingress.ChatKeySource(
		prepared.Resolved.Correlation,
	) == clydeingress.ChatKeySourceAnonymousReplay {
		return
	}

	chat := cmp.Or(
		strings.TrimSpace(prepared.Resolved.Cursor.ConversationID),
		clydeingress.ChatKey(prepared.Resolved.Correlation),
		clydeingress.ChatKey(correlation.FromContext(ctx)),
	)
	if chat == "" {
		return
	}

	backend, err := s.providerRegistry.Lookup(BackendAnthropic)
	if err != nil {
		return
	}

	scheduler, ok := backend.(interface {
		ScheduleKeepAlive(ctx context.Context, entry anthropic.KeepAliveEntry)
	})
	if !ok {
		return
	}

	profile := s.resolveAnthropicKeepAliveProfile(ctx)
	login := ""
	if s.anthr != nil {
		if accountID, err := s.anthr.AccountID(ctx); err == nil {
			login = strings.TrimSpace(accountID)
		}
	}

	scheduler.ScheduleKeepAlive(
		ctx,
		anthropic.KeepAliveEntry{
			Profile: profile,
			Chat:    chat,
			Login:   login,
			LastReq: prepared.Request,
			TTL:     anthropicRequestCacheTTL(prepared.Request),
		},
	)
}

func hasPromptCacheActivity(result adapterprovider.Result) bool {
	return result.Usage.CachedTokens() > 0 ||
		result.Usage.CacheReadTokens > 0 ||
		result.Usage.WrittenTokens() > 0 ||
		result.DerivedCacheCreationTokens > 0
}

func (s *Server) resolveAnthropicKeepAliveProfile(ctx context.Context) authprofile.ProfileID {
	providerKey := authprofile.ProviderKey(adapterresolver.ProviderAnthropic.String())
	if s.deps.AuthDispatcher != nil {
		if profile, err := s.deps.AuthDispatcher.ResolveProfile(ctx, providerKey); err == nil &&
			profile != "" {
			return profile
		}
	}

	if profile, ok := authprofile.ProfileOverrideFromContext(
		ctx,
		providerKey,
	); ok && profile != "" {
		return profile
	}

	return authprofile.DefaultProfile
}

func anthropicRequestCacheTTL(req anthropic.Request) string {
	ttl := ""

	for _, block := range req.SystemBlocks {
		if block.CacheControl == nil || block.CacheControl.TTL == "" {
			continue
		}

		if block.CacheControl.TTL == "1h" {
			return "1h"
		}

		if ttl == "" {
			ttl = block.CacheControl.TTL
		}
	}

	for _, msg := range req.Messages {
		for _, block := range msg.Content {
			if block.CacheControl == nil || block.CacheControl.TTL == "" {
				continue
			}

			if block.CacheControl.TTL == "1h" {
				return "1h"
			}

			if ttl == "" {
				ttl = block.CacheControl.TTL
			}
		}
	}

	return ttl
}

const (
	anthropicLineageMaxConversations = 512
	anthropicLineageMaxMessageIDs    = 32
)

type anthropicLineageSnapshot struct {
	PreviousMessageID  string
	PreviousMessageIDs []string
}

type anthropicLineageEntry struct {
	lastMessageID string
	messageIDs    []string
}

type anthropicLineageTracker struct {
	mu      sync.Mutex
	entries map[string]*anthropicLineageEntry
	order   []string
}

func (t *anthropicLineageTracker) Record(conversationKey, messageID string) {
	if t == nil {
		return
	}

	key := strings.TrimSpace(conversationKey)
	msgID := strings.TrimSpace(messageID)
	if key == "" || msgID == "" {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.entries == nil {
		t.entries = make(map[string]*anthropicLineageEntry)
	}

	if entry, ok := t.entries[key]; ok && entry != nil {
		entry.lastMessageID = msgID
		if len(entry.messageIDs) == 0 || entry.messageIDs[len(entry.messageIDs)-1] != msgID {
			entry.messageIDs = append(entry.messageIDs, msgID)
			if len(entry.messageIDs) > anthropicLineageMaxMessageIDs {
				start := len(entry.messageIDs) - anthropicLineageMaxMessageIDs
				trimmed := make([]string, anthropicLineageMaxMessageIDs)
				copy(trimmed, entry.messageIDs[start:])
				entry.messageIDs = trimmed
			}
		}

		t.moveToBackLocked(key)

		return
	}

	for len(t.entries) >= anthropicLineageMaxConversations && len(t.order) > 0 {
		oldest := t.order[0]
		t.order = t.order[1:]
		delete(t.entries, oldest)
	}

	t.entries[key] = &anthropicLineageEntry{
		lastMessageID: msgID,
		messageIDs:    []string{msgID},
	}
	t.order = append(t.order, key)
}

func (t *anthropicLineageTracker) Lookup(conversationKey string) (anthropicLineageSnapshot, bool) {
	empty := anthropicLineageSnapshot{
		PreviousMessageID:  "",
		PreviousMessageIDs: nil,
	}
	if t == nil {
		return empty, false
	}

	key := strings.TrimSpace(conversationKey)
	if key == "" {
		return empty, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	entry, ok := t.entries[key]
	if !ok || entry == nil {
		return empty, false
	}

	ids := make([]string, len(entry.messageIDs))
	copy(ids, entry.messageIDs)

	return anthropicLineageSnapshot{
		PreviousMessageID:  entry.lastMessageID,
		PreviousMessageIDs: ids,
	}, true
}

func (t *anthropicLineageTracker) moveToBackLocked(key string) {
	for i, existing := range t.order {
		if existing != key {
			continue
		}

		copy(t.order[i:], t.order[i+1:])
		t.order[len(t.order)-1] = key

		return
	}

	t.order = append(t.order, key)
}

func (s *Server) recordAnthropicLineage(
	ctx context.Context,
	req ChatRequest,
	resolved *adapterresolver.ResolvedRequest,
	upstreamResponseID string,
) {
	if s == nil {
		return
	}

	key := anthropicLineageConversationKey(ctx, req, resolved)
	if key == "" {
		return
	}

	s.anthropicLineage.Record(key, upstreamResponseID)
}

func anthropicLineageConversationKey(
	ctx context.Context,
	req ChatRequest,
	resolved *adapterresolver.ResolvedRequest,
) string {
	if resolved != nil {
		if id := strings.TrimSpace(resolved.Cursor.ConversationID); id != "" {
			return id
		}

		if clydeingress.ChatKeySource(
			resolved.Correlation,
		) != clydeingress.ChatKeySourceAnonymousReplay {
			if id := strings.TrimSpace(clydeingress.ChatKey(resolved.Correlation)); id != "" {
				return id
			}
		}
	}

	if id := ingressContextForRequest(req).ConversationID; id != "" {
		return id
	}

	if id := strings.TrimSpace(req.User); id != "" {
		return id
	}

	corr := correlation.FromContext(ctx)
	if clydeingress.ChatKeySource(corr) != clydeingress.ChatKeySourceAnonymousReplay {
		if id := strings.TrimSpace(clydeingress.ChatKey(corr)); id != "" {
			return id
		}
	}

	return ""
}
