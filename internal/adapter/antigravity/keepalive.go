package antigravity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"goodkind.io/clyde/internal/livetrack"
)

const (
	keepAliveInterval = 270 * time.Second
	keepAliveDeadline = 285 * time.Second
)

var (
	errKeepAliveAccount = errors.New("the Antigravity account changed")
	errKeepAliveUsage   = errors.New("keepalive response omitted prompt usage")
)

type keepAliveManager struct {
	mu      sync.Mutex
	active  map[keepAliveKey]*keepAliveTurn
	running sync.WaitGroup
}

type keepAliveKey struct {
	chat        string
	fingerprint string
}

type keepAliveTurn struct {
	manager   *keepAliveManager
	key       keepAliveKey
	cancel    context.CancelFunc
	policy    keepAlivePolicy
	start     func(time.Time)
	startedAt time.Time
	now       func() time.Time
	succeeded bool
	closed    bool
}

func newKeepAliveManager(group *livetrack.Group) *keepAliveManager {
	var manager keepAliveManager
	manager.active = make(map[keepAliveKey]*keepAliveTurn)
	group.AddHookBefore(livetrack.PhaseIngress, "antigravity.prompt_cache", manager.shutdown)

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
					"adapter.antigravity.keepalive_wait_panic",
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
		slog.WarnContext(ctx, "adapter.antigravity.keepalive_shutdown_timeout", "err", ctx.Err())

		return fmt.Errorf("stop prompt cache keepalives: %w", ctx.Err())
	}
}

// LeaveChat applies the provider's close policy when a chat changes routes.
//
// An HTTP response ending does not close a chat.
//
// Example:
//   - A switch to another provider cancels pings when stop-on-close is enabled.
func (backend *Provider) LeaveChat(chat string) {
	manager := backend.keepAlives
	if manager == nil {
		return
	}

	manager.mu.Lock()
	defer manager.mu.Unlock()

	for key, turn := range manager.active {
		if key.chat != chat {
			continue
		}

		turn.closed = true
		if turn.policy.stopOnClose {
			delete(manager.active, key)
			turn.cancel()
		}
	}
}

// Reserve a chat before the model lookup. A slow response from an older turn
// must never replace a newer turn's timer.
func (manager *keepAliveManager) begin(chat, fingerprint string) *keepAliveTurn {
	if manager == nil || chat == "" || fingerprint == "" {
		return nil
	}

	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.active == nil {
		return nil
	}

	key := keepAliveKey{chat: chat, fingerprint: fingerprint}
	if previous := manager.active[key]; previous != nil {
		previous.cancel()
		slog.Debug("adapter.antigravity.keepalive_replaced", "conversation_id", chat)
	}

	var turn keepAliveTurn
	turn.key = key
	turn.manager = manager
	turn.cancel = func() {}
	manager.active[key] = &turn

	return &turn
}

func (turn *keepAliveTurn) prepare(
	ctx context.Context,
	backend *Provider,
	request CodeAssistEnvelope,
	token string,
	identity WireIdentity,
) {
	policy := backend.keepAlivePolicy(ctx, token, turn.key.fingerprint, request.Model, identity)
	if policy.maxPings <= 0 || ctx.Err() != nil {
		return
	}

	manager := turn.manager
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.active[turn.key] != turn || (turn.closed && policy.stopOnClose) {
		return
	}

	// A successful HTTP request ends before the next turn in the chat.
	pingCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	turn.cancel = cancel
	turn.policy = policy
	turn.startedAt = backend.now()
	turn.now = backend.now
	turn.start = func(refreshedAt time.Time) {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		if manager.active[turn.key] != turn {
			return
		}

		manager.running.Go(func() {
			defer turn.stop()
			defer func() {
				if recovered := recover(); recovered != nil {
					slog.ErrorContext(
						pingCtx,
						"adapter.antigravity.keepalive_panic",
						"err",
						fmt.Sprintf("panic of type %T", recovered),
					)
				}
			}()
			turn.run(pingCtx, backend, request, refreshedAt)
		})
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

// Only the foreground stream calls promptRead and finish.
func (turn *keepAliveTurn) promptRead() {
	if turn.start != nil {
		turn.start(turn.now())
		turn.start = nil
	}
}

func (turn *keepAliveTurn) finish() {
	if !turn.succeeded || turn.policy.maxPings <= 0 {
		turn.stop()

		return
	}

	if turn.start != nil {
		turn.start(turn.startedAt)
		turn.start = nil
	}
}

func (turn *keepAliveTurn) run(
	ctx context.Context,
	backend *Provider,
	request CodeAssistEnvelope,
	refreshed time.Time,
) {
	log := slog.With("request_id", request.RequestID, "model", request.Model)

	for sequence := int64(1); sequence <= turn.policy.maxPings; sequence++ {
		delay := refreshed.Add(keepAliveInterval).Sub(backend.now())
		log.DebugContext(
			ctx,
			"adapter.antigravity.keepalive_scheduled",
			"delay",
			delay,
			"sequence",
			sequence,
		)
		select {
		case <-ctx.Done():
			log.DebugContext(ctx, "adapter.antigravity.keepalive_canceled")

			return
		case <-time.After(delay):
		}

		now := backend.now()
		if now.Round(0).Sub(refreshed.Round(0)) > keepAliveDeadline {
			log.DebugContext(ctx, "adapter.antigravity.keepalive_expired")

			return
		}

		usage, err := backend.ping(ctx, turn.key.fingerprint, keepAliveRequest(request, sequence))
		if err != nil {
			log.DebugContext(
				ctx,
				"adapter.antigravity.keepalive_failed",
				"error_type",
				fmt.Sprintf("%T", err),
			)

			return
		}

		// Code Assist includes cache hits in promptTokenCount.
		uncached := max(0, usage.Prompt-usage.Cached)
		log.DebugContext(
			ctx,
			"adapter.antigravity.keepalive_usage",
			"cached_tokens",
			usage.Cached,
			"uncached_tokens",
			uncached,
		)
		if usage.Cached <= uncached {
			return
		}

		refreshed = now
	}
}

func (backend *Provider) ping(
	ctx context.Context,
	fingerprint string,
	request CodeAssistEnvelope,
) (streamUsage, error) {
	var usage streamUsage
	token, current, err := backend.authorization(ctx)
	if err != nil {
		return usage, err
	}

	if current != fingerprint {
		return usage, errKeepAliveAccount
	}

	headers, _, err := backend.streamOutboundHeaders(ctx, request.Project)
	if err != nil {
		return usage, err
	}

	response, err := backend.client.Stream(ctx, token, request, headers)
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(
				ctx,
				"adapter.antigravity.keepalive_send_failed",
				"request_id",
				request.RequestID,
			)
		}

		return usage, fmt.Errorf("send prompt cache keepalive: %w", err)
	}
	defer response.Body.Close()
	err = scanStream(
		ctx,
		response.Body,
		func(chunk streamChunk) (bool, error) {
			if !hasPromptUsage(chunk.Response.Usage) {
				return false, nil
			}

			usage = *chunk.Response.Usage

			return true, nil
		},
	)
	if err != nil {
		return usage, err
	}

	if !hasPromptUsage(&usage) {
		return usage, errKeepAliveUsage
	}

	return usage, nil
}
