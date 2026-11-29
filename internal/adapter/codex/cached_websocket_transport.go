package codex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"goodkind.io/clyde/codexwire"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/gklog/correlation"
)

var errWebsocketWarmupMissingResponseID = errors.New(
	"codex websocket warmup failed: missing response_id",
)

// runWebsocketWithCache implements the parity-superset path. The
// transport takes a cached session keyed on ConversationID, computes
// a delta of the input items relative to the prior baseline, sets
// previous_response_id from the cache entry, sends one frame, and
// returns the session to the cache on success. On any error the
// session is invalidated. Reference: codex-rs/core/src/client.rs
// stream_responses().
func runWebsocketWithCache(
	ctx context.Context,
	cfg WebsocketTransportConfig,
	payload ResponseCreateWsRequest,
	emit func(adapterrender.Event) error,
) (RunResult, bool, error) {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}

	conv := strings.TrimSpace(cfg.ConversationID)
	fullInput := payload.Input
	session, payload, hit := acquireCachedSession(ctx, cfg, payload, fullInput, log)
	if !hit {
		opened, err := openSessionAndWarmup(ctx, cfg, payload, log)
		if err != nil {
			logWarmupFallbackUncached(ctx, log, cfg, conv, err)
			freshCfg := cfg
			freshCfg.SessionCache = nil
			freshCfg.Prewarm = false

			return runWebsocketFreshDial(ctx, freshCfg, payload, emit)
		}

		session = opened
		if strings.TrimSpace(session.LastResponseID) != "" {
			payload = WithPreviousResponseID(payload, session.LastResponseID, fullInput)
		}
	}

	logWebsocketPrepared(ctx, cfg, payload, cachedWebsocketTelemetry(hit))
	logCachedFrameSent(ctx, log, cfg, conv, payload, len(fullInput))

	result, responseStarted, err := writeAndParseWebsocketRequest(
		ctx,
		session.Conn,
		cfg,
		payload,
		emit,
		false,
	)
	if err != nil {
		cfg.SessionCache.Invalidate(ctx, conv, "ws_io_error")

		return result, responseStarted, err
	}

	session.LastResponseID = strings.TrimSpace(result.ResponseID)
	if session.LastResponseID == "" {
		// Server completed without an id. Drop the connection rather
		// than re-cache without a chain anchor.
		cfg.SessionCache.Invalidate(ctx, conv, "missing_response_id")

		return result, responseStarted, nil
	}

	storeCachedSession(ctx, log, cfg, session, payload, fullInput)

	return result, responseStarted, nil
}

func logWarmupFallbackUncached(
	ctx context.Context,
	log *slog.Logger,
	cfg WebsocketTransportConfig,
	conv string,
	err error,
) {
	log.WarnContext(
		ctx,
		"adapter.codex.ws_session.warmup_fallback_uncached",
		"concern",
		"adapter.providers.codex.request",
		"component",
		"adapter",
		"subcomponent",
		"codex",
		"conversation_id",
		conv,
		"request_id",
		cfg.RequestID,
		"err",
		err.Error(),
	)
}

func cachedWebsocketTelemetry(hit bool) TransportTelemetry {
	return TransportTelemetry{
		WebsocketConnectionReuse: hit,
		RequestID:                "",
		CursorRequestID:          "",
		Correlation: correlation.
			Context{
			TraceID:            "",
			SpanID:             "",
			ParentSpanID:       "",
			RequestID:          "",
			IdentityAttributes: nil,
		},

		Alias:                  "",
		UpstreamModel:          "",
		Transport:              "",
		ServiceTier:            "",
		PromptCacheKey:         "",
		ClientMetadata:         nil,
		InputCount:             0,
		ToolCount:              0,
		NativeShellCount:       0,
		NativeCustomCount:      0,
		FunctionToolCount:      0,
		WebsocketWarmup:        false,
		WebsocketPrewarmUsed:   false,
		WebsocketPrewarmFailed: false,
		PreviousResponseID:     "",
		TurnStatePresent:       false,
		FallbackToHTTP:         false,
		ContextWindowError:     false,
	}
}

func logCachedFrameSent(
	ctx context.Context,
	log *slog.Logger,
	cfg WebsocketTransportConfig,
	conv string,
	payload ResponseCreateWsRequest,
	fullInputCount int,
) {
	log.InfoContext(
		ctx,
		"adapter.codex.frame.sent",
		"concern",
		"adapter.providers.codex.request",
		"component",
		"adapter",
		"subcomponent",
		"codex",
		"conversation_id",
		conv,
		"request_id",
		cfg.RequestID,
		"prev_response_id",
		payload.PreviousResponseID,
		"delta_input_count",
		len(payload.Input),
		"full_input_count",
		fullInputCount,
		"is_warmup",
		false,
	)
}

func storeCachedSession(
	ctx context.Context,
	log *slog.Logger,
	cfg WebsocketTransportConfig,
	session *WebsocketSession,
	payload ResponseCreateWsRequest,
	fullInput []codexwire.InputItem,
) {
	session.Model = payload.Model
	session.PromptCacheKey = payload.PromptCacheKey
	session.LastInputItems = cloneInputItems(fullInput)
	session.FrameCount++
	cfg.SessionCache.Put(ctx, session)
	log.InfoContext(
		ctx,
		"adapter.codex.ws_session.put",
		"concern",
		"adapter.providers.codex.request",
		"component",
		"adapter",
		"subcomponent",
		"codex",
		"conversation_id",
		strings.TrimSpace(cfg.ConversationID),
		"last_response_id",
		session.LastResponseID,
		"frame_count",
		session.FrameCount,
	)
}

// acquireCachedSession looks up a cached websocket session for the
// conversation, validates compatibility, computes the input delta,
// and returns the session with payload patched to chain off the
// session's previous_response_id. Returns hit=false when the cache
// misses, the session is incompatible, or the delta is not extensible.
// On invalidation the session is removed from the cache.
func acquireCachedSession(
	ctx context.Context,
	cfg WebsocketTransportConfig,
	payload ResponseCreateWsRequest,
	fullInput []codexwire.InputItem,
	log *slog.Logger,
) (*WebsocketSession, ResponseCreateWsRequest, bool) {
	conv := strings.TrimSpace(cfg.ConversationID)
	session, hit := cfg.SessionCache.Take(ctx, conv)
	if !hit {
		return nil, payload, false
	}

	log.InfoContext(
		ctx,
		"adapter.codex.ws_session.taken",
		"concern",
		"adapter.providers.codex.request",
		"component",
		"adapter",
		"subcomponent",
		"codex",
		"conversation_id",
		conv,
		"last_response_id",
		session.LastResponseID,
		"session_model",
		session.Model,
		"request_model",
		payload.Model,
		"frame_count",
		session.FrameCount,
		"age_ms",
		clock.Since(session.OpenedAt).Milliseconds(),
	)
	if !websocketSessionCompatible(session, payload) {
		cfg.SessionCache.invalidateEntry(session, "model_mismatch")

		return nil, payload, false
	}

	delta := ComputeDelta(session.LastInputItems, fullInput)
	switch {
	case delta.Ok:
		return session, WithPreviousResponseID(payload, session.LastResponseID, delta.Items), true
	case delta.Reason == "no_extension":
		cfg.SessionCache.invalidateEntry(session, "no_extension")

		return nil, payload, false
	default:
		cfg.SessionCache.invalidateEntry(session, delta.Reason)

		return nil, payload, false
	}
}

// openSessionAndWarmup dials a fresh websocket, sends the warmup
// frame (generate=false, empty input, no prev), captures the
// response_id, and returns a populated WebsocketSession ready to
// carry a real frame. The caller is responsible for installing the
// session in the cache after the first real frame succeeds.
func openSessionAndWarmup(
	ctx context.Context,
	cfg WebsocketTransportConfig,
	payload ResponseCreateWsRequest,
	log *slog.Logger,
) (*WebsocketSession, error) {
	conv := strings.TrimSpace(cfg.ConversationID)
	conn, statusCode, _, err := dialResponsesWebsocketWithAuthRefresh(ctx, cfg)
	if statusCode == http.StatusUpgradeRequired {
		return nil, ErrWebsocketFallbackToHTTP
	}

	if err != nil {
		return nil, err
	}

	warmup := WithWarmupGenerateFalse(payload)
	warmup.Tools = []codexwire.ToolSpec{}
	warmup.Input = []codexwire.InputItem{}
	warmup.PreviousResponseID = ""
	prewarmTimeout := cfg.PrewarmTimeout
	if prewarmTimeout <= 0 {
		prewarmTimeout = defaultWebsocketPrewarmTimeout
	}

	_ = conn.SetReadDeadline(clock.Now().Add(prewarmTimeout))
	warmupResult, _, warmupErr := writeAndParseWebsocketRequest(
		ctx,
		conn,
		cfg,
		warmup,
		func(adapterrender.Event) error {
			return nil
		},
		true,
	)
	_ = conn.SetReadDeadline(time.Time{})
	if warmupErr != nil || strings.TrimSpace(warmupResult.ResponseID) == "" {
		_ = conn.Close()

		return nil, warmupFailure(ctx, log, conv, warmupErr)
	}

	now := clock.Now()
	session := &WebsocketSession{
		Conn:               conn,
		ConversationID:     conv,
		Model:              payload.Model,
		PromptCacheKey:     payload.PromptCacheKey,
		LastResponseID:     warmupResult.ResponseID,
		OpenedAt:           now,
		LastUsed:           now,
		LastInputItems:     nil,
		FrameCount:         0,
		Closed:             false,
		InvalidationReason: "",
	}
	if log != nil {
		log.InfoContext(
			ctx,
			"adapter.codex.ws_session.opened",
			"concern",
			"adapter.providers.codex.request",
			"component",
			"adapter",
			"subcomponent",
			"codex",
			"conversation_id",
			conv,
			"warmup_response_id",
			warmupResult.ResponseID,
		)
	}

	return session, nil
}

func warmupFailure(
	ctx context.Context,
	log *slog.Logger,
	conv string,
	warmupErr error,
) error {
	if warmupErr != nil {
		log.WarnContext(
			ctx,
			"adapter.codex.ws_session.warmup_failed",
			"concern",
			"adapter.providers.codex.request",
			"component",
			"adapter",
			"subcomponent",
			"codex",
			"conversation_id",
			conv,
			"err",
			warmupErr.Error(),
		)

		return fmt.Errorf("codex websocket warmup failed: %w", warmupErr)
	}

	log.WarnContext(
		ctx,
		"adapter.codex.ws_session.warmup_missing_response_id",
		"concern",
		"adapter.providers.codex.request",
		"component",
		"adapter",
		"subcomponent",
		"codex",
		"conversation_id",
		conv,
	)

	return errWebsocketWarmupMissingResponseID
}

func websocketSessionCompatible(session *WebsocketSession, payload ResponseCreateWsRequest) bool {
	if session == nil {
		return false
	}

	sessionModel := strings.TrimSpace(session.Model)
	requestModel := strings.TrimSpace(payload.Model)
	if sessionModel != "" && requestModel != "" && sessionModel != requestModel {
		return false
	}

	sessionPromptCacheKey := strings.TrimSpace(session.PromptCacheKey)
	requestPromptCacheKey := strings.TrimSpace(payload.PromptCacheKey)
	if sessionPromptCacheKey != "" && requestPromptCacheKey != "" &&
		sessionPromptCacheKey != requestPromptCacheKey {
		return false
	}

	return true
}
