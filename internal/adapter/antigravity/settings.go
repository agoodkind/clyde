package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
)

const (
	businessLicensed = "business_licensed_enterprise"
	businessPayGo    = "business_agent_platform_paygo"
	businessBaseURL  = "https://businessaicode.googleapis.com"
)

var errConfigUnavailable = errors.New("AI Code did not provide experiment configuration")

type experimentConfig struct {
	flags  experimentFlags
	models map[string]availableModel
}

type configResponse struct {
	ExperimentConfig     *configFlags       `json:"experimentConfig"`
	AvailableExperiences []configExperience `json:"availableExperiences"`
}

type configFlags struct {
	ExperimentFlags []experimentFlag `json:"experimentFlags"`
}

type configExperience struct {
	Name          string              `json:"name"`
	SurfaceConfig *experienceSettings `json:"surfaceConfig"`
}

type experienceSettings struct {
	ClientModelEnumName string          `json:"clientModelEnumName"`
	ModelExperiments    experimentFlags `json:"modelExperiments"`
	Disabled            bool            `json:"disabled"`
}

func businessTrack(track string) bool {
	return track == businessLicensed || track == businessPayGo
}

func (p *Provider) configURL(
	ctx context.Context,
	token string,
	fingerprint string,
	track string,
) (string, error) {
	origin := p.aicodeBaseURL
	if origin == "" {
		return "", errConfigUnavailable
	}

	if !businessTrack(track) {
		return origin + fetchConfigPath, nil
	}

	if origin == defaultAICodeBaseURL {
		origin = businessBaseURL
	}

	if track == businessPayGo {
		return origin + "/v1beta:fetchDefaultConfig", nil
	}

	var credential Credential
	credential.AccessToken = token
	credential.Fingerprint = fingerprint
	project, err := p.projects.Project(ctx, credential)
	if err != nil {
		return "", err
	}

	return origin + "/v1beta/projects/" + url.PathEscape(
		project,
	) + "/locations/global:fetchConfig", nil
}

func (p *Provider) experimentConfig(
	ctx context.Context,
	token string,
	fingerprint string,
	track string,
) *experimentConfig {
	fetch := func() (*experimentConfig, error) {
		endpoint, err := p.configURL(ctx, token, fingerprint, track)
		if err != nil {
			return nil, err
		}

		data, err := p.readAICode(ctx, token, endpoint)
		if err != nil {
			return nil, err
		}

		return decodeExperimentConfig(ctx, data)
	}

	key := track + "\x00" + fingerprint
	config, err := p.experiments.config.load(ctx, key, p.now(), experimentRefresh, fetch)
	if err != nil {
		slog.DebugContext(ctx, "adapter.antigravity.config_unavailable", "err", err)

		return nil
	}

	return config
}

func decodeExperimentConfig(ctx context.Context, data []byte) (*experimentConfig, error) {
	var response configResponse
	err := json.Unmarshal(data, &response)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.config_invalid")

		return nil, fmt.Errorf("decode AI Code configuration: %w", err)
	}

	if response.ExperimentConfig == nil {
		return nil, errConfigUnavailable
	}

	config := &experimentConfig{
		flags:  make(experimentFlags),
		models: make(map[string]availableModel),
	}

	for _, flag := range response.ExperimentConfig.ExperimentFlags {
		config.flags[flag.Name] = flag.experimentValue
	}

	for _, experience := range response.AvailableExperiences {
		settings := experience.SurfaceConfig
		if settings == nil || settings.Disabled {
			continue
		}

		var entry availableModel
		entry.Model = settings.ClientModelEnumName
		entry.ModelExperiments.Experiments = settings.ModelExperiments
		config.models[experience.Name] = entry
	}

	return config, nil
}

func (config *experimentConfig) policy(
	model string,
	enum string,
	catalog map[string]availableModel,
) keepAlivePolicy {
	if catalog == nil {
		return effectiveKeepAlivePolicy(model, enum, config.models, config.flags)
	}

	merged := maps.Clone(catalog)

	for name, experience := range config.models {
		base := catalog[name]
		if experience.Model == "" {
			experience.Model = base.Model
		}

		experience.IgnoreExperimentNames = base.IgnoreExperimentNames
		overrides := make(experimentFlags)
		maps.Copy(overrides, base.ModelExperiments.Experiments)
		maps.Copy(overrides, experience.ModelExperiments.Experiments)
		experience.ModelExperiments.Experiments = overrides
		merged[name] = experience
	}

	return effectiveKeepAlivePolicy(model, enum, merged, config.flags)
}

func effectiveKeepAlivePolicy(
	model string,
	enum string,
	models map[string]availableModel,
	flags experimentFlags,
) keepAlivePolicy {
	entry, found := models[model]
	knownEnum := enum != ""
	if enum == "" {
		enum = strings.TrimSpace(entry.Model)
	}

	if !found && enum == "" {
		enum = model
	}

	if enum == "" {
		return entry.keepAlivePolicy(flags)
	}

	// Aliases for the same provider model share its settings. Resolve the
	// catalog in a stable order before applying the exact wire entry.
	var effective availableModel
	effective.ModelExperiments.Experiments = make(experimentFlags)

	for _, wireID := range slices.Sorted(maps.Keys(models)) {
		other := models[wireID]
		if wireID != model && strings.TrimSpace(other.Model) == enum {
			found = true
			maps.Copy(effective.ModelExperiments.Experiments, other.ModelExperiments.Experiments)
			effective.IgnoreExperimentNames = append(
				effective.IgnoreExperimentNames,
				other.IgnoreExperimentNames...,
			)
		}
	}

	if !found && !knownEnum {
		var disabled keepAlivePolicy

		return disabled
	}

	maps.Copy(effective.ModelExperiments.Experiments, entry.ModelExperiments.Experiments)
	effective.IgnoreExperimentNames = append(
		effective.IgnoreExperimentNames,
		entry.IgnoreExperimentNames...,
	)

	return effective.keepAlivePolicy(flags)
}
