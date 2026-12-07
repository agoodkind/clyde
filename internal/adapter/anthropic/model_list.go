package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	adaptermodel "goodkind.io/clyde/internal/adapter/model"
	"goodkind.io/clyde/internal/adapter/modeldiscovery"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/slogger"
)

const (
	modelListPageLimit      = "1000"
	modelListMessagesSuffix = "/messages"
	modelListModelsSuffix   = "/models"
	modelLifecycleRetired   = "retired"
)

var (
	errModelListerConfig = errors.New("anthropic model lister config invalid")
	errModelListUpstream = errors.New("anthropic models upstream error")
)

var anthropicModelsLog = slogger.Concern(slogger.ConcernAdapterModelsCatalog)

// ModelLister lists the models that the Claude account offers through the
// Anthropic Models API. Each successful pass also gives the Client the model
// line of each model for wire flavor selection.
type ModelLister struct {
	client    *Client
	http      *http.Client
	modelsURL string
	beta      string
}

// NewModelLister builds a lister for the Anthropic Models API.
//
// The lister reads tokens from the Client's OAuth source and retries once with
// a refreshed token after a 401. It sends the Client's anthropic-version value.
//
// Inputs:
//   - client: the Anthropic Client that supplies auth, the messages URL, and
//     the anthropic-version value, and that receives model lines. The
//     messages URL must end in /messages.
//   - httpClient: the HTTP client for Models API requests.
//   - anthropicBeta: the anthropic_beta value from [adapter.anthropic.oauth].
func NewModelLister(
	client *Client,
	httpClient *http.Client,
	anthropicBeta string,
) (*ModelLister, error) {
	log := anthropicModelsLog.Logger()
	if client == nil || client.oauth == nil || httpClient == nil {
		log.Warn(
			"anthropic.models.lister_config_invalid",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"client_present",
			client != nil,
			"http_client_present",
			httpClient != nil,
		)

		return nil, fmt.Errorf(
			"%w: client, oauth source, and http client are required",
			errModelListerConfig,
		)
	}

	modelsURL, err := modelsURLFromMessagesURL(client.cfg.MessagesURL)
	if err != nil {
		return nil, err
	}

	return &ModelLister{
		client:    client,
		http:      httpClient,
		modelsURL: modelsURL,
		beta:      anthropicBeta,
	}, nil
}

// URL returns the Models API URL that the lister requests.
//
// The adapter records this URL on the egress session for each discovery call.
//
// Example:
//
//	https://api.anthropic.com/v1/models
func (lister *ModelLister) URL() string { return lister.modelsURL }

// ListModels requests every page of the Models API.
//
// It skips retired models and stores the model line of each listed model on
// the Client for wire flavor selection.
//
// Requests:
//   - GET <models URL>?limit=1000
//   - GET <models URL>?limit=1000&after_id=<last_id> while has_more is true
func (lister *ModelLister) ListModels(ctx context.Context) ([]modeldiscovery.Model, error) {
	log := anthropicModelsLog.Logger()
	started := clock.Now()
	models := make([]modeldiscovery.Model, 0)
	lines := make(map[string]string)
	afterID := ""
	pageCount := 0

	for {
		page, err := lister.fetchPage(ctx, afterID)
		if err != nil {
			return nil, err
		}

		pageCount++

		for _, info := range page.Data {
			if info.Lifecycle == modelLifecycleRetired {
				continue
			}

			models = append(models, info.discoveryModel())
			if info.Line != "" {
				lines[info.ID] = info.Line
			}
		}

		if !page.HasMore || page.LastID == "" {
			break
		}

		afterID = page.LastID
	}

	lister.client.modelLines.Store(&lines)
	log.InfoContext(
		ctx,
		"anthropic.models.listed",
		"concern",
		slogger.ConcernAdapterModelsCatalog,
		"subcomponent",
		"anthropic",
		"count",
		len(models),
		"pages",
		pageCount,
		"duration_ms",
		clock.Since(started).Milliseconds(),
	)

	return models, nil
}

func (lister *ModelLister) fetchPage(ctx context.Context, afterID string) (modelListPage, error) {
	log := anthropicModelsLog.Logger()

	var page modelListPage

	token, err := lister.client.oauth.Token(ctx)
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.models.auth_lookup_failed",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"err",
			err.Error(),
		)

		return page, fmt.Errorf("anthropic models oauth token: %w", err)
	}

	page, status, err := lister.requestPage(ctx, afterID, token)
	if status == http.StatusUnauthorized {
		if freshToken := lister.client.recoverTokenAfter401(ctx, "", token); freshToken != "" {
			page, _, err = lister.requestPage(ctx, afterID, freshToken)
		}
	}

	return page, err
}

func (lister *ModelLister) requestPage(
	ctx context.Context,
	afterID string,
	token string,
) (modelListPage, int, error) {
	log := anthropicModelsLog.Logger()

	var page modelListPage

	req, err := lister.newPageRequest(ctx, afterID, token)
	if err != nil {
		return page, 0, err
	}

	resp, err := lister.http.Do(req)
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.models.request_failed",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"url",
			lister.modelsURL,
			"err",
			err.Error(),
		)

		return page, 0, fmt.Errorf("get anthropic models: %w", err)
	}

	defer discardBody(resp)

	requestID := resp.Header.Get("Request-Id")
	if resp.StatusCode != http.StatusOK {
		log.WarnContext(
			ctx,
			"anthropic.models.upstream_error",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"status",
			resp.StatusCode,
			"request_id",
			requestID,
		)

		return page, resp.StatusCode, fmt.Errorf(
			"%w: status %d request_id %q",
			errModelListUpstream,
			resp.StatusCode,
			requestID,
		)
	}

	err = json.NewDecoder(resp.Body).Decode(&page)
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.models.decode_failed",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"request_id",
			requestID,
			"err",
			err.Error(),
		)

		return page, resp.StatusCode, fmt.Errorf("decode anthropic models page: %w", err)
	}

	return page, resp.StatusCode, nil
}

func (lister *ModelLister) newPageRequest(
	ctx context.Context,
	afterID string,
	token string,
) (*http.Request, error) {
	log := anthropicModelsLog.Logger()
	query := url.Values{}
	query.Set("limit", modelListPageLimit)
	if afterID != "" {
		query.Set("after_id", afterID)
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		lister.modelsURL+"?"+query.Encode(),
		nil,
	)
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.models.request_build_failed",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"url",
			lister.modelsURL,
			"err",
			err.Error(),
		)

		return nil, fmt.Errorf("build anthropic models request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Anthropic-Version", lister.client.cfg.OAuthAnthropicVersion)
	req.Header.Set("Anthropic-Beta", lister.beta)
	req.Header.Set("Accept", "application/json")

	return req, nil
}

func (c *Client) currentModelLines() map[string]string {
	lines := c.modelLines.Load()
	if lines == nil {
		return nil
	}

	return *lines
}

func modelsURLFromMessagesURL(messagesURL string) (string, error) {
	log := anthropicModelsLog.Logger()
	trimmed := strings.TrimSpace(messagesURL)

	parsed, err := url.Parse(trimmed)
	if err != nil {
		log.Warn(
			"anthropic.models.messages_url_invalid",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"url",
			trimmed,
			"err",
			err.Error(),
		)

		return "", fmt.Errorf("parse anthropic messages_url %q: %w", trimmed, err)
	}

	prefix, found := strings.CutSuffix(parsed.Path, modelListMessagesSuffix)
	if !found || parsed.RawQuery != "" {
		log.Warn(
			"anthropic.models.messages_url_invalid",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"url",
			trimmed,
		)

		return "", fmt.Errorf(
			"%w: messages_url %q must end in %s",
			errModelListerConfig,
			trimmed,
			modelListMessagesSuffix,
		)
	}

	parsed.Path = prefix + modelListModelsSuffix

	return parsed.String(), nil
}

func discardBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

type modelListPage struct {
	Data    []modelInfo `json:"data"`
	HasMore bool        `json:"has_more"`
	LastID  string      `json:"last_id"`
}

type modelInfo struct {
	ID             string            `json:"id"`
	DisplayName    string            `json:"display_name"`
	Line           string            `json:"line"`
	Lifecycle      string            `json:"lifecycle"`
	MaxInputTokens int               `json:"max_input_tokens"`
	MaxTokens      int               `json:"max_tokens"`
	Capabilities   modelCapabilities `json:"capabilities"`
}

type capabilitySupport struct {
	Supported bool `json:"supported"`
}

type modelCapabilities struct {
	Effort     effortCapability   `json:"effort"`
	ImageInput capabilitySupport  `json:"image_input"`
	Thinking   thinkingCapability `json:"thinking"`
}

type effortCapability struct {
	Supported bool              `json:"supported"`
	Low       capabilitySupport `json:"low"`
	Medium    capabilitySupport `json:"medium"`
	High      capabilitySupport `json:"high"`
	XHigh     capabilitySupport `json:"xhigh"`
	Max       capabilitySupport `json:"max"`
}

type thinkingCapability struct {
	Types thinkingTypes `json:"types"`
}

type thinkingTypes struct {
	Adaptive capabilitySupport `json:"adaptive"`
}

type effortLevel struct {
	name    string
	support capabilitySupport
}

func (effort effortCapability) levels() []string {
	if !effort.Supported {
		return nil
	}

	candidates := []effortLevel{
		{name: adaptermodel.EffortLow, support: effort.Low},
		{name: adaptermodel.EffortMedium, support: effort.Medium},
		{name: adaptermodel.EffortHigh, support: effort.High},
		{name: adaptermodel.EffortXHigh, support: effort.XHigh},
		{name: adaptermodel.EffortMax, support: effort.Max},
	}

	levels := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.support.Supported {
			levels = append(levels, candidate.name)
		}
	}

	return levels
}

func (info modelInfo) discoveryModel() modeldiscovery.Model {
	return modeldiscovery.Model{
		ID:               info.ID,
		DisplayName:      info.DisplayName,
		Line:             info.Line,
		MaxInputTokens:   info.MaxInputTokens,
		MaxOutputTokens:  info.MaxTokens,
		Efforts:          info.Capabilities.Effort.levels(),
		SupportsVision:   info.Capabilities.ImageInput.Supported,
		AdaptiveThinking: info.Capabilities.Thinking.Types.Adaptive.Supported,
	}
}

var _ modeldiscovery.Lister = (*ModelLister)(nil)
