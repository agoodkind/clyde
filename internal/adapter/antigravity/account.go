package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/gklog/correlation"
)

const (
	fetchUserInfoPath    = "/v1internal:fetchUserInfo"
	fetchConfigPath      = "/v1alpha:fetchConfig"
	defaultAICodeBaseURL = "https://aicode.googleapis.com"
	userInfoCacheTTL     = time.Hour
	userInfoRetryBackoff = 5 * time.Minute
)

type projectRequest struct {
	Project string `json:"project"`
}

type userInfoCache struct {
	mu      sync.Mutex
	fetched map[string]time.Time
	failed  map[string]time.Time
}

func (cache *userInfoCache) needsFetch(fingerprint string, now time.Time) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if fetchedAt, ok := cache.fetched[fingerprint]; ok && now.Sub(fetchedAt) < userInfoCacheTTL {
		return false
	}

	if failedAt, ok := cache.failed[fingerprint]; ok && now.Sub(failedAt) < userInfoRetryBackoff {
		return false
	}

	return true
}

func (cache *userInfoCache) recordSuccess(fingerprint string, now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if cache.fetched == nil {
		cache.fetched = make(map[string]time.Time)
	}

	cache.fetched[fingerprint] = now
	delete(cache.failed, fingerprint)
}

func (cache *userInfoCache) recordFailure(fingerprint string, now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if cache.failed == nil {
		cache.failed = make(map[string]time.Time)
	}

	cache.failed[fingerprint] = now
}

func (p *Provider) ensureUserInfo(
	ctx context.Context,
	identity WireIdentity,
	token string,
	fingerprint string,
) {
	if !identity.HasRequestLabels || token == "" || fingerprint == "" {
		return
	}

	now := p.now()
	if !p.userInfo.needsFetch(fingerprint, now) {
		return
	}

	if _, err := p.projectRequest(ctx, token, fingerprint, fetchUserInfoPath); err != nil {
		p.userInfo.recordFailure(fingerprint, now)
		slog.DebugContext(ctx, "adapter.antigravity.user_info_failed", "err", err)

		return
	}

	p.userInfo.recordSuccess(fingerprint, now)
}

func (p *Provider) ensureAICodeConfig(
	ctx context.Context,
	identity WireIdentity,
	token string,
	fingerprint string,
) {
	if !identity.HasRequestLabels || p.aicodeBaseURL == "" || token == "" || fingerprint == "" {
		return
	}

	now := p.now()
	if !p.aicodeConfig.needsFetch(fingerprint, now) {
		return
	}

	headers, err := p.outboundHeaders(ctx, "")
	if err != nil {
		p.aicodeConfig.recordFailure(fingerprint, now)
		slog.DebugContext(ctx, "adapter.antigravity.aicode_config_headers_failed", "err", err)

		return
	}

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		p.aicodeBaseURL+fetchConfigPath,
		nil,
	)
	if err != nil {
		p.aicodeConfig.recordFailure(fingerprint, now)
		slog.DebugContext(ctx, "adapter.antigravity.aicode_config_request_failed", "err", err)

		return
	}

	applyOutboundHeaders(request.Header, headers, token)
	request.Header.Del(headerContentType)

	response, err := p.client.httpClient.Do(request)
	if err != nil {
		p.aicodeConfig.recordFailure(fingerprint, now)
		slog.DebugContext(ctx, "adapter.antigravity.aicode_config_failed", "err", err)

		return
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxUpstreamErrorBytes))

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		p.aicodeConfig.recordFailure(fingerprint, now)
		slog.DebugContext(
			ctx,
			"adapter.antigravity.aicode_config_rejected",
			"status",
			response.StatusCode,
		)

		return
	}

	p.aicodeConfig.recordSuccess(fingerprint, now)
}

func (p *Provider) projectRequest(
	ctx context.Context,
	token string,
	fingerprint string,
	path string,
) ([]byte, error) {
	if token == "" {
		return nil, errMissingAccessToken
	}

	project, err := p.projects.Project(
		ctx,
		Credential{
			AccessToken:  token,
			RefreshToken: "",
			ExpiresAt:    time.Time{},
			Fingerprint:  fingerprint,
		},
	)
	if err != nil {
		return nil, err
	}

	headers, err := p.outboundHeaders(ctx, project)
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(projectRequest{Project: project})
	if err != nil {
		return nil, fmt.Errorf("encode Code Assist project request: %w", err)
	}

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		p.client.baseURL+path,
		bytes.NewReader(body),
	)
	if err != nil {
		return nil, fmt.Errorf("create Code Assist project request: %w", err)
	}

	applyOutboundHeaders(request.Header, headers, token)

	started := clock.Now()
	response, err := p.client.httpClient.Do(request)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.project_request_failed", "err", err)

		return nil, fmt.Errorf("send Code Assist project request: %w", err)
	}

	if path == quotaSummaryPath && p.captureStore.RecordingEnabled() {
		captureCodeAssist(
			p.captureStore,
			correlation.FromContext(ctx),
			request,
			response,
			body,
			quotaCaptureConcern,
			"",
			started,
		)
	}

	defer response.Body.Close()

	data, err := io.ReadAll(io.LimitReader(response.Body, maxUpstreamErrorBytes))
	if err != nil {
		return nil, fmt.Errorf("read Code Assist project response: %w", err)
	}

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, ParseUpstreamErrorWithHeaders(response.StatusCode, data, response.Header)
	}

	return data, nil
}
