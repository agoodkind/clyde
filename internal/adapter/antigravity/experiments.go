package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	experimentRefresh    = time.Minute
	keepAliveEnabledFlag = "enable-prompt-cache-keep-alive"
	keepAliveLimitFlag   = "prompt_cache_keep_alive_max_pings"
	keepAliveCloseFlag   = "claude-keepalive-stop-on-close"
)

type keepAlivePolicy struct {
	maxPings    int64
	stopOnClose bool
}

type experimentValue struct {
	BoolValue bool        `json:"boolValue"`
	IntValue  json.Number `json:"intValue"`
}

type experimentFlag struct {
	experimentValue

	Name string `json:"name"`
}

type listExperimentsResponse struct {
	Flags []experimentFlag `json:"flags"`
}

type experimentFlags map[string]experimentValue

type modelExperiments struct {
	Experiments experimentFlags `json:"experiments"`
}

func (model availableModel) flag(account experimentFlags, name string) experimentValue {
	if slices.Contains(model.IgnoreExperimentNames, name) {
		var ignored experimentValue

		return ignored
	}

	if value, found := model.ModelExperiments.Experiments[name]; found {
		return value
	}

	return account[name]
}

func (p *Provider) keepAlivePolicy(
	ctx context.Context,
	token string,
	fingerprint string,
	model string,
	identity WireIdentity,
) keepAlivePolicy {
	var disabled keepAlivePolicy

	model = strings.TrimSpace(model)
	if token == "" || fingerprint == "" || model == "" {
		return disabled
	}

	track := identity.AicodeAccountTrack
	if businessTrack(track) {
		config := p.experimentConfig(ctx, token, fingerprint, track)
		if config == nil {
			return disabled
		}

		return config.policy(model, identity.ModelEnums[model], nil)
	}

	flags := p.accountExperiments(ctx, token, fingerprint)
	if flags == nil {
		return disabled
	}

	models, err := p.modelCatalog(ctx, token, fingerprint, experimentRefresh)
	if err != nil {
		return disabled
	}

	if flags["use-aicode-mendel"].BoolValue && p.aicodeBaseURL != "" {
		config := p.experimentConfig(ctx, token, fingerprint, track)
		if config != nil {
			return config.policy(model, identity.ModelEnums[model], models)
		}
	}

	return effectiveKeepAlivePolicy(model, identity.ModelEnums[model], models, flags)
}

func (model availableModel) keepAlivePolicy(flags experimentFlags) keepAlivePolicy {
	var disabled keepAlivePolicy

	if !model.flag(flags, keepAliveEnabledFlag).BoolValue {
		return disabled
	}

	limit, err := model.flag(flags, keepAliveLimitFlag).IntValue.Int64()
	if err != nil || limit <= 0 {
		return disabled
	}

	return keepAlivePolicy{
		maxPings:    limit,
		stopOnClose: model.flag(flags, keepAliveCloseFlag).BoolValue,
	}
}

func (p *Provider) accountExperiments(
	ctx context.Context,
	token string,
	fingerprint string,
) experimentFlags {
	fetch := func() (experimentFlags, error) {
		data, requestErr := p.projectRequest(ctx, token, fingerprint, listExperimentsPath)
		if requestErr != nil {
			return nil, requestErr
		}

		var result listExperimentsResponse
		decodeErr := json.Unmarshal(data, &result)
		if decodeErr != nil {
			slog.WarnContext(ctx, "adapter.antigravity.experiments_invalid")

			return nil, fmt.Errorf("decode Code Assist experiments: %w", decodeErr)
		}

		values := make(experimentFlags, len(result.Flags))
		for _, flag := range result.Flags {
			values[flag.Name] = flag.experimentValue
		}

		return values, nil
	}

	flags, err := p.experiments.account.load(ctx, fingerprint, p.now(), experimentRefresh, fetch)
	if err != nil {
		slog.DebugContext(ctx, "adapter.antigravity.experiments_unavailable", "err", err)

		return nil
	}

	return flags
}

type experimentCache struct {
	account experimentSource[experimentFlags]
	models  experimentSource[map[string]availableModel]
	config  experimentSource[*experimentConfig]
}

type experimentData interface {
	experimentFlags | map[string]availableModel | *experimentConfig
}

type experimentSource[T experimentData] struct {
	mu      sync.Mutex
	entries map[string]*experimentSnapshot[T]
}

type experimentSnapshot[T experimentData] struct {
	at    time.Time
	ready chan struct{}
	value T
	err   error
}

// Concurrent requests for one account share the same fetch. If the refresh
// fails, Clyde skips pings until the next refresh.
func (source *experimentSource[T]) load(
	ctx context.Context,
	fingerprint string,
	now time.Time,
	maxAge time.Duration,
	fetch func() (T, error),
) (T, error) {
	source.mu.Lock()
	if entry := source.entries[fingerprint]; entry != nil {
		if entry.ready != nil {
			ready := entry.ready
			source.mu.Unlock()

			select {
			case <-ready:
				return entry.value, entry.err
			case <-ctx.Done():
				slog.WarnContext(
					ctx,
					"adapter.antigravity.experiment_wait_canceled",
					"err",
					ctx.Err(),
				)

				return nil, fmt.Errorf("wait for Code Assist experiments: %w", ctx.Err())
			}
		}

		if entry.err != nil {
			maxAge = min(maxAge, experimentRefresh)
		}

		if now.Sub(entry.at) < maxAge {
			source.mu.Unlock()

			return entry.value, entry.err
		}
	}

	entry := source.startLocked(fingerprint, now)
	source.mu.Unlock()

	entry.value, entry.err = fetch()
	source.mu.Lock()
	close(entry.ready)
	entry.ready = nil
	if ctx.Err() != nil {
		delete(source.entries, fingerprint)
	}

	source.mu.Unlock()

	return entry.value, entry.err
}

func (source *experimentSource[T]) startLocked(
	fingerprint string,
	now time.Time,
) *experimentSnapshot[T] {
	if source.entries == nil {
		source.entries = make(map[string]*experimentSnapshot[T])
	}

	for key, stale := range source.entries {
		if stale.ready == nil && now.Sub(stale.at) >= modelEnumCacheTTL {
			delete(source.entries, key)
		}
	}

	entry := &experimentSnapshot[T]{at: now, ready: make(chan struct{}), value: nil, err: nil}
	source.entries[fingerprint] = entry

	return entry
}
