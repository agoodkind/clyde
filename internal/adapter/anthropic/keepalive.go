package anthropic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/livetrack"
)

const (
	defaultKeepAliveInterval5m = 270 * time.Second
	defaultKeepAliveInterval1h = 55 * time.Minute
	defaultKeepAliveMaxPings   = 3
	cacheWarmUserContent       = "<cache_warm/>"
)

var errKeepAliveClientUnconfigured = errors.New("anthropic keepalive client is not configured")

type keepAliveManager struct {
	mu       sync.Mutex
	active   map[keepAliveKey]*keepAliveTurn
	running  sync.WaitGroup
	nextTurn atomic.Uint64
	cfg      config.AnthropicPromptCacheKeepAliveConfig
	now      func() time.Time
}

type keepAliveKey struct {
	profile authprofile.ProfileID
	chat    string
	login   string
}

// KeepAliveEntry describes a completed turn eligible for background prompt
// cache keepalive warm pings.
type KeepAliveEntry struct {
	Profile authprofile.ProfileID
	Chat    string
	Login   string
	LastReq Request
	TTL     string
}

type keepAliveTurn struct {
	manager *keepAliveManager
	key     keepAliveKey
	order   uint64
	cancel  context.CancelFunc
}

func newKeepAliveManager(
	group *livetrack.Group,
	cfg config.AnthropicPromptCacheKeepAliveConfig,
	now func() time.Time,
) *keepAliveManager {
	if now == nil {
		now = time.Now
	}

	var manager keepAliveManager
	manager.active = make(map[keepAliveKey]*keepAliveTurn)
	manager.cfg = cfg
	manager.now = now
	if group != nil {
		group.AddHookBefore(livetrack.PhaseIngress, "anthropic.prompt_cache", manager.shutdown)
	}

	return &manager
}

func (manager *keepAliveManager) shutdown(ctx context.Context) error {
	manager.mu.Lock()
	for _, turn := range manager.active {
		turn.cancel()
	}

	manager.active = nil
	manager.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.ErrorContext(
					ctx,
					"adapter.anthropic.keepalive_wait_panic",
					"err",
					fmt.Sprintf("panic of type %T", recovered),
				)
			}
		}()
		manager.running.Wait()
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		slog.WarnContext(ctx, "adapter.anthropic.keepalive_shutdown_timeout", "err", ctx.Err())

		return fmt.Errorf("stop anthropic prompt cache keepalives: %w", ctx.Err())
	}
}

func (turn *keepAliveTurn) stop() {
	manager := turn.manager
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.active[turn.key] == turn {
		delete(manager.active, turn.key)
		turn.cancel()
	}
}

// BuildCacheWarmRequest builds a minimal non-streaming warm request from the
// last Anthropic request in a chat.
//
// It clears tools, tool choice, thinking, output config, context management,
// and header callbacks, sets max_tokens to 1, and appends a lightweight user
// sentinel message while preserving system blocks and prior messages without
// mutating the input slices.
//
// Example:
//   - Input with Stream=true, MaxTokens=4096, and 2 messages produces a
//     Request with Stream=false, MaxTokens=1, Tools=nil, ToolChoice=nil,
//     Thinking=nil, OutputConfig=nil, and 3 messages ending in a user text
//     block "<cache_warm/>".
func BuildCacheWarmRequest(last Request) Request {
	warm := last
	warm.Stream = false
	warm.MaxTokens = 1
	warm.Thinking = nil
	warm.OutputConfig = nil
	warm.ContextManagement = nil
	warm.Tools = nil
	warm.ToolChoice = nil
	warm.OnHeaders = nil
	warm.SystemBlocks = slices.Clone(last.SystemBlocks)

	var warmBlock ContentBlock
	warmBlock.Type = string(wireBlockText)
	warmBlock.Text = cacheWarmUserContent

	messages := make([]Message, len(last.Messages)+1)
	copy(messages, last.Messages)
	messages[len(last.Messages)] = Message{
		Role:    "user",
		Content: []ContentBlock{warmBlock},
	}
	warm.Messages = messages

	return warm
}

// WarmCache sends a single cache-warming request derived from req through
// the provider's Anthropic client.
//
// It strips tools and header callbacks via [BuildCacheWarmRequest], sends the
// non-streaming request, and drains and closes the response body before
// returning. Returns an error when the client is unconfigured or the upstream
// request fails.
//
// Example:
//   - A 200 OK JSON response drains the body and returns nil.
//   - A nil client returns "anthropic keepalive client is not configured".
func (p *Provider) WarmCache(ctx context.Context, req Request) error {
	if p == nil || p.client == nil {
		return errKeepAliveClientUnconfigured
	}

	warmReq := BuildCacheWarmRequest(req)
	resp, err := p.client.Do(ctx, warmReq)
	if err != nil {
		if ctx.Err() == nil {
			p.log.WarnContext(ctx, "adapter.anthropic.keepalive_warm_failed", "err", err)
		}

		return fmt.Errorf("warm anthropic prompt cache: %w", err)
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	return nil
}

// ScheduleKeepAlive schedules background prompt cache warm pings for the
// given profile, chat, and login account.
//
// Calling ScheduleKeepAlive replaces and cancels any active timer for the same
// (profile, chat, login) key. When entry.Login is empty and the provider's
// client exposes an account ID, ScheduleKeepAlive derives login from the
// client. It is a no-op when keepalives are disabled or entry.Chat is empty.
//
// Example:
//   - Scheduling chat "chat-1" with ttl "1h" starts a background timer using
//     the 55m default interval for up to 3 warm pings.
func (p *Provider) ScheduleKeepAlive(
	ctx context.Context,
	entry KeepAliveEntry,
) {
	if p == nil || p.keepAlives == nil || !p.keepAlives.cfg.Enabled || entry.Chat == "" {
		return
	}

	profile := entry.Profile
	if profile == "" {
		profile = authprofile.DefaultProfile
	}

	login := strings.TrimSpace(entry.Login)
	if login == "" && p.client != nil {
		if accountID, err := p.client.AccountID(ctx); err == nil {
			login = strings.TrimSpace(accountID)
		}
	}

	manager := p.keepAlives
	interval, maxPings := manager.resolveSchedule(entry.TTL)
	key := keepAliveKey{profile: profile, chat: entry.Chat, login: login}

	manager.mu.Lock()
	if manager.active == nil {
		manager.mu.Unlock()

		return
	}

	if previous := manager.active[key]; previous != nil {
		previous.cancel()
		p.log.DebugContext(
			ctx,
			"adapter.anthropic.keepalive_replaced",
			"conversation_id",
			entry.Chat,
			"profile",
			profile.String(),
		)
	}

	pingCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	turn := &keepAliveTurn{
		manager: manager,
		key:     key,
		order:   manager.nextTurn.Add(1),
		cancel:  cancel,
	}
	manager.active[key] = turn
	manager.running.Go(func() {
		p.runKeepAliveLoop(pingCtx, turn, entry.Chat, entry.LastReq, interval, maxPings)
	})
	manager.mu.Unlock()
}

func (manager *keepAliveManager) resolveSchedule(ttl string) (time.Duration, int) {
	interval := defaultKeepAliveInterval5m
	if manager.cfg.Interval > 0 {
		interval = time.Duration(manager.cfg.Interval)
	} else if ttl == "1h" {
		interval = defaultKeepAliveInterval1h
	}

	maxPings := defaultKeepAliveMaxPings
	if manager.cfg.MaxPings > 0 {
		maxPings = manager.cfg.MaxPings
	}

	return interval, maxPings
}

func (p *Provider) runKeepAliveLoop(
	pingCtx context.Context,
	turn *keepAliveTurn,
	chat string,
	lastReq Request,
	interval time.Duration,
	maxPings int,
) {
	defer turn.stop()
	defer func() {
		if recovered := recover(); recovered != nil {
			p.log.ErrorContext(
				pingCtx,
				"adapter.anthropic.keepalive_panic",
				"conversation_id",
				chat,
				"err",
				fmt.Sprintf("panic of type %T", recovered),
			)
		}
	}()

	for sequence := 1; sequence <= maxPings; sequence++ {
		timer := time.NewTimer(interval)
		select {
		case <-pingCtx.Done():
			timer.Stop()
			p.log.DebugContext(
				pingCtx,
				"adapter.anthropic.keepalive_canceled",
				"conversation_id",
				chat,
				"sequence",
				sequence,
			)

			return
		case <-timer.C:
		}

		if err := p.WarmCache(pingCtx, lastReq); err != nil {
			if pingCtx.Err() == nil {
				p.log.WarnContext(
					pingCtx,
					"adapter.anthropic.keepalive_failed",
					"conversation_id",
					chat,
					"sequence",
					sequence,
					"err",
					err,
				)
			}

			return
		}

		p.log.DebugContext(
			pingCtx,
			"adapter.anthropic.keepalive_sent",
			"conversation_id",
			chat,
			"sequence",
			sequence,
		)
	}
}

// LeaveChat cancels active keepalive timers for chat when StopOnClose is
// enabled.
//
// When a chat switches to another provider route, the provider registry calls
// LeaveChat so idle Anthropic keepalive timers stop immediately if StopOnClose
// is true.
//
// Example:
//   - A switch to another provider cancels pings for "chat-1" when StopOnClose
//     is true.
func (p *Provider) LeaveChat(ctx context.Context, chat string) {
	if p == nil || p.keepAlives == nil || chat == "" {
		return
	}

	manager := p.keepAlives
	if !manager.cfg.StopOnClose {
		return
	}

	manager.mu.Lock()
	defer manager.mu.Unlock()

	for key, turn := range manager.active {
		if key.chat != chat {
			continue
		}

		delete(manager.active, key)
		turn.cancel()
		p.log.DebugContext(
			ctx,
			"adapter.anthropic.keepalive_left_chat",
			"conversation_id",
			chat,
			"profile",
			key.profile.String(),
		)
	}
}
