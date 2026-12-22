package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
)

const availableModelsPath = "/v1internal:fetchAvailableModels"

var errMissingModels = errors.New("model response from Code Assist did not include a catalog")

type availableModelsResponse struct {
	Models map[string]availableModel `json:"models"`
}

type availableModel struct {
	Model string `json:"model"`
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

	var ids []string

	for id := range result.Models {
		trimmed := strings.TrimSpace(id)
		if trimmed != "" {
			ids = append(ids, trimmed)
		}
	}

	slices.Sort(ids)

	return ids, nil
}
