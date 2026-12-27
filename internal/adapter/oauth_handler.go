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
	isSubagent := anthropic.IsSubagentMetadata(req.MetadataValues())
	lineageKey := anthropicLineageConversationKey(ctx, req, resolved)
	var previousMessageID string
	var previousMessageIDs []string
	var threadType string
	emitLineage := false
	if lineageKey != "" {
		emitLineage = true
		if snapshot, ok := s.lookupAnthropicLineage(lineageKey); ok {
			previousMessageID = snapshot.PreviousMessageID
			previousMessageIDs = snapshot.PreviousMessageIDs
		}

		threadType = anthropic.ThreadTypeForLineage(previousMessageID)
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
			TTL:     anthropic.RequestCacheTTL(prepared.Request),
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

type anthropicLineageStore interface {
	RecordLineage(conversationKey, messageID string)
	LookupLineage(conversationKey string) (anthropic.LineageSnapshot, bool)
}

func (s *Server) lookupAnthropicLineage(key string) (anthropic.LineageSnapshot, bool) {
	var zero anthropic.LineageSnapshot
	if s == nil || s.providerRegistry == nil || key == "" {
		return zero, false
	}

	backend, err := s.providerRegistry.Lookup(BackendAnthropic)
	if err != nil {
		return zero, false
	}

	store, ok := backend.(anthropicLineageStore)
	if !ok {
		return zero, false
	}

	return store.LookupLineage(key)
}

func (s *Server) recordAnthropicLineage(
	ctx context.Context,
	req ChatRequest,
	resolved *adapterresolver.ResolvedRequest,
	upstreamResponseID string,
) {
	if s == nil || s.providerRegistry == nil {
		return
	}

	key := anthropicLineageConversationKey(ctx, req, resolved)
	if key == "" {
		return
	}

	backend, err := s.providerRegistry.Lookup(BackendAnthropic)
	if err != nil {
		return
	}

	if store, ok := backend.(anthropicLineageStore); ok {
		store.RecordLineage(key, upstreamResponseID)
	}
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
