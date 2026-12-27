package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

const (
	availableModelsPath = "/v1internal:fetchAvailableModels"
	modelEnumCacheTTL   = 15 * time.Minute
)

var errMissingModels = errors.New("model response from Code Assist did not include a catalog")

type availableModelsResponse struct {
	Models map[string]availableModel `json:"models"`
}

type availableModel struct {
	SupportsMidConversationDeveloperInstructions bool             `json:"supportsMidConversationDeveloperInstructions"`
	Model                                        string           `json:"model"`
	ModelExperiments                             modelExperiments `json:"modelExperiments"`
	IgnoreExperimentNames                        []string         `json:"ignoreExperimentNames"`
}

func (p *Provider) modelCatalog(
	ctx context.Context,
	token string,
	fingerprint string,
	maxAge time.Duration,
) (map[string]availableModel, error) {
	fetch := func() (map[string]availableModel, error) {
		return p.fetchAvailableModels(ctx, token, fingerprint)
	}

	return p.experiments.models.load(ctx, fingerprint, p.now(), maxAge, fetch)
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

	models, err := p.modelCatalog(ctx, token, fingerprint, 0)
	if err != nil {
		return nil, err
	}

	ids := make([]string, 0, len(models))

	for id := range models {
		ids = append(ids, id)
	}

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

	models := make(map[string]availableModel, len(result.Models))

	for id, entry := range result.Models {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			models[trimmed] = entry
		}
	}

	return models, nil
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

	if businessTrack(identity.AicodeAccountTrack) {
		config := p.experimentConfig(ctx, token, fingerprint, identity.AicodeAccountTrack)
		if config == nil {
			return ""
		}

		return config.models[trimmed].Model
	}

	models, err := p.modelCatalog(ctx, token, fingerprint, modelEnumCacheTTL)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(models[trimmed].Model)
}

func (p *Provider) resolveDeveloperInstructions(
	ctx context.Context,
	token string,
	fingerprint string,
	model string,
	body *GenerateContentRequest,
) error {
	hasDeveloper := false

	for _, message := range body.Contents {
		if message.Role == roleDeveloper {
			hasDeveloper = true

			break
		}
	}

	if !hasDeveloper {
		return nil
	}

	if p.systemPromptPrefix != "" {
		adapted := make([]content, 0, len(body.Contents))
		for _, message := range body.Contents {
			if message.Role != roleDeveloper {
				adapted = append(adapted, message)

				continue
			}

			adapted = append(adapted, wrapDeveloperAsSystemMessage(message))
		}

		body.Contents = adapted

		return nil
	}

	models, err := p.modelCatalog(ctx, token, fingerprint, modelEnumCacheTTL)
	if err != nil {
		return err
	}

	if models[model].SupportsMidConversationDeveloperInstructions {
		return nil
	}

	adapted := make([]content, 0, len(body.Contents))
	for _, message := range body.Contents {
		if message.Role != roleDeveloper {
			adapted = append(adapted, message)

			continue
		}

		adapted = append(adapted, wrapDeveloperAsUser(message))
	}

	body.Contents = adapted

	return nil
}

func wrapDeveloperAsUser(message content) content {
	var textParts []string
	var otherParts []part

	for _, item := range message.Parts {
		if item.Text != nil {
			if trimmed := strings.TrimSpace(*item.Text); trimmed != "" {
				textParts = append(textParts, trimmed)
			}

			continue
		}

		otherParts = append(otherParts, item)
	}

	result := content{Role: roleUser, Parts: nil}
	if len(textParts) > 0 {
		wrapped := "<developer_instructions>\n" +
			strings.Join(textParts, "\n\n") +
			"\n</developer_instructions>"
		result.Parts = append(result.Parts, textPart(wrapped))
	}

	result.Parts = append(result.Parts, otherParts...)

	return result
}
