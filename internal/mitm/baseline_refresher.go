package mitm

import (
	"context"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm/capture"
)

const baselineRefreshDebounce = 2 * time.Second

type baselineRefresher struct {
	mu     sync.Mutex
	timers map[string]*time.Timer
}

var defaultBaselineRefresher = &baselineRefresher{
	timers: map[string]*time.Timer{},
	mu: sync.
		Mutex{},
}

// queueBaselineRefresh debounces a baseline refresh for every configured
// upstream matching provider, reading the deduped shape corpus from store and
// writing the new baseline through it. A nil store or disabled drift is a
// no-op.
func queueBaselineRefresh(
	ctx context.Context,
	store *capture.Store,
	cfg config.MITMConfig,
	provider string,
	log *slog.Logger,
) {
	if log == nil {
		log = slog.Default()
	}

	dcfg := cfg.Drift
	upstreams := effectiveDriftUpstreams(cfg)
	if !dcfg.Enabled || len(upstreams) == 0 || store == nil {
		return
	}

	for upstream, entry := range upstreams {
		if !upstreamMatchesProvider(upstream, provider) {
			continue
		}

		opts := BaselineRefreshOptions{
			Upstream:        upstream,
			IncludeUA:       entry.IncludeUA,
			ExcludeUA:       entry.ExcludeUA,
			RequireBodyKeys: entry.RequireBodyKeys,
			ForbidBodyKeys:  entry.ForbidBodyKeys,
			Log:             log.With("upstream", upstream, "provider", provider),
		}
		defaultBaselineRefresher.schedule(ctx, store, opts)
	}
}

func (r *baselineRefresher) schedule(
	ctx context.Context,
	store *capture.Store,
	opts BaselineRefreshOptions,
) {
	if r == nil {
		return
	}

	key := strings.TrimSpace(opts.Upstream)
	if key == "" {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if existing := r.timers[key]; existing != nil {
		existing.Stop()
	}

	// Detach the context for the scheduled work so the timer survives
	// the originating request. context.WithoutCancel preserves values
	// (correlation IDs, slog handlers) without inheriting deadlines.
	scheduledCtx := context.WithoutCancel(ctx)
	r.timers[key] = time.AfterFunc(
		baselineRefreshDebounce,
		func() {
			outcome, err := RefreshBaseline(scheduledCtx, store, opts)
			if err != nil {
				opts.Log.WarnContext(
					scheduledCtx,
					"mitm.baseline.refresh_failed",
					"concern",
					"providers.mitm.wire",
					"err",
					err,
				)
			} else if outcome.Updated {
				level := slog.LevelInfo
				if outcome.Diverged {
					level = slog.LevelWarn
				}

				opts.Log.LogAttrs(
					scheduledCtx,
					level,
					"mitm.baseline.refreshed",
					slog.String("concern", "providers.mitm.wire"),
					slog.Bool("created", outcome.Created),
					slog.Bool("diverged", outcome.Diverged),
					slog.String("summary", outcome.Summary),
				)
			}

			r.mu.Lock()
			delete(r.timers, key)
			r.mu.Unlock()
		},
	)
}

func upstreamMatchesProvider(upstream string, provider string) bool {
	want := ProviderForUpstream(upstream)
	if want == "" {
		return true
	}

	return strings.EqualFold(want, strings.TrimSpace(provider))
}

// effectiveDriftUpstreams returns the configured drift upstreams augmented with
// the default Antigravity CLI filter when Antigravity MITM capture is enabled
// and no explicit antigravity drift upstream was configured.
func effectiveDriftUpstreams(cfg config.MITMConfig) map[string]config.MITMDriftUpstreamCfg {
	out := make(map[string]config.MITMDriftUpstreamCfg, len(cfg.Drift.Upstreams)+1)
	maps.Copy(out, cfg.Drift.Upstreams)

	if _, configured := out[string(driftUpstreamAntigravity)]; !configured &&
		len(cfg.Providers) > 0 &&
		cfg.EnabledFor(string(driftProviderAntigravity)) {
		out[string(driftUpstreamAntigravity)] = config.MITMDriftUpstreamCfg{
			IncludeUA: []string{"antigravity/cli/"},
			ExcludeUA: nil,
			RequireBodyKeys: []string{
				"model",
				"project",
				"request",
				"requestId",
				"requestType",
				"userAgent",
			},
			ForbidBodyKeys: nil,
		}
	}

	return out
}
