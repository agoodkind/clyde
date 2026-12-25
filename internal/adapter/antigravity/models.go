package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	availableModelsPath   = "/v1internal:fetchAvailableModels"
	modelEnumCacheTTL     = 15 * time.Minute
	modelEnumRetryBackoff = time.Minute
)

var errMissingModels = errors.New("model response from Code Assist did not include a catalog")

type availableModelsResponse struct {
	Models map[string]availableModel `json:"models"`
}

type availableModel struct {
	Model string `json:"model"`
}

type modelEnumCache struct {
	mu        sync.Mutex
	enums     map[string]string
	fetchedAt time.Time
	failedAt  time.Time
}

func (cache *modelEnumCache) lookup(model string, now time.Time) (string, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if !cache.fetchedAt.IsZero() && now.Sub(cache.fetchedAt) < modelEnumCacheTTL {
		return cache.enums[model], true
	}

	if !cache.failedAt.IsZero() && now.Sub(cache.failedAt) < modelEnumRetryBackoff {
		return cache.enums[model], true
	}

	return "", false
}

func (cache *modelEnumCache) store(enums map[string]string, now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	cache.enums = enums
	cache.fetchedAt = now
	cache.failedAt = time.Time{}
}

func (cache *modelEnumCache) recordFailure(now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	cache.failedAt = now
}

// AvailableModels lists the account's wire model IDs from Code Assist.
//
// Results:
//   - model IDs: sorted non-empty model names returned by fetchAvailableModels.
//   - error: auth, project discovery, HTTP transport, or decode failure.
func (p *Provider) AvailableModels(ctx context.Context) ([]string, error) {
	token, fingerprint, err := p.authorization(ctx)
	if err != nil {
		return nil, err
	}

	models, err := p.fetchAvailableModels(ctx, token, fingerprint)
	if err != nil {
		return nil, err
	}

	ids := make([]string, 0, len(models))
	enums := make(map[string]string, len(models))

	for id, entry := range models {
		trimmedID := strings.TrimSpace(id)
		if trimmedID == "" {
			continue
		}

		ids = append(ids, trimmedID)
		if trimmedEnum := strings.TrimSpace(entry.Model); trimmedEnum != "" {
			enums[trimmedID] = trimmedEnum
		}
	}

	p.modelEnums.store(enums, p.now())
	slices.Sort(ids)

	return ids, nil
}

func (p *Provider) fetchAvailableModels(
	ctx context.Context,
	token string,
	fingerprint string,
) (map[string]availableModel, error) {
	data, err := p.projectRequest(ctx, token, fingerprint, availableModelsPath)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.model_discovery_failed", "err", err)

		return nil, fmt.Errorf("discover Antigravity account models: %w", err)
	}

	var result availableModelsResponse
	if err := json.Unmarshal(data, &result); err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.model_response_invalid", "err", err)

		return nil, fmt.Errorf("decode Code Assist model response: %w", err)
	}

	if result.Models == nil {
		return nil, errMissingModels
	}

	return result.Models, nil
}

func (p *Provider) resolveModelEnum(
	ctx context.Context,
	identity WireIdentity,
	model string,
	token string,
	fingerprint string,
) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" || !identity.HasRequestLabels {
		return ""
	}

	if fromBaseline := strings.TrimSpace(identity.ModelEnums[trimmed]); fromBaseline != "" {
		return fromBaseline
	}

	now := p.now()
	if cached, hit := p.modelEnums.lookup(trimmed, now); hit {
		return cached
	}

	models, err := p.fetchAvailableModels(ctx, token, fingerprint)
	if err != nil {
		p.modelEnums.recordFailure(now)

		return ""
	}

	enums := make(map[string]string, len(models))
	for id, entry := range models {
		trimmedID := strings.TrimSpace(id)
		trimmedEnum := strings.TrimSpace(entry.Model)
		if trimmedID != "" && trimmedEnum != "" {
			enums[trimmedID] = trimmedEnum
		}
	}

	p.modelEnums.store(enums, now)

	return enums[trimmed]
}
