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
	fetchUserInfoPath            = "/v1internal:fetchUserInfo"
	retrieveUserQuotaSummaryPath = "/v1internal:retrieveUserQuotaSummary"
	fetchAdminControlsPath       = "/v1internal:fetchAdminControls"
	listExperimentsPath          = "/v1internal:listExperiments"
	writeTrajectoryAclsPath      = "/v1internal:writeTrajectoryAcls"
	fetchConfigPath              = "/v1alpha:fetchConfig"
	fetchLicensesPath            = "/v1alpha:fetchLicenses"
	defaultAICodeBaseURL         = "https://aicode.googleapis.com"
	userInfoCacheTTL             = time.Hour
	userInfoRetryBackoff         = 5 * time.Minute
	lifecycleCacheMaxEntries     = 512
)

type projectRequest struct {
	Project string `json:"project"`
}

type writeTrajectoryAclsRequest struct {
	TrajectoryID string `json:"trajectoryId"`
}

type userInfoCache struct {
	mu      sync.Mutex
	fetched map[string]time.Time
	failed  map[string]time.Time
}

func (cache *userInfoCache) needsFetch(key string, now time.Time) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if fetchedAt, ok := cache.fetched[key]; ok && now.Sub(fetchedAt) < userInfoCacheTTL {
		return false
	}

	if failedAt, ok := cache.failed[key]; ok && now.Sub(failedAt) < userInfoRetryBackoff {
		return false
	}

	return true
}

func (cache *userInfoCache) recordSuccess(key string, now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if cache.fetched == nil {
		cache.fetched = make(map[string]time.Time)
	}

	if len(cache.fetched) >= lifecycleCacheMaxEntries {
		for existingKey, ts := range cache.fetched {
			if now.Sub(ts) >= userInfoCacheTTL {
				delete(cache.fetched, existingKey)
			}
		}
	}

	cache.fetched[key] = now
	delete(cache.failed, key)
}

func (cache *userInfoCache) recordFailure(key string, now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if cache.failed == nil {
		cache.failed = make(map[string]time.Time)
	}

	cache.failed[key] = now
}

func (p *Provider) ensureSessionStartup(
	ctx context.Context,
	identity WireIdentity,
	token string,
	fingerprint string,
) {
	if !identity.HasRequestLabels || token == "" || fingerprint == "" {
		return
	}

	for _, path := range []string{
		fetchUserInfoPath,
		retrieveUserQuotaSummaryPath,
		fetchAdminControlsPath,
	} {
		p.ensureCachedProjectCall(ctx, token, fingerprint, path)
	}

	if !businessTrack(identity.AicodeAccountTrack) {
		p.accountExperiments(ctx, token, fingerprint)
	}

	if p.aicodeBaseURL != "" {
		p.experimentConfig(ctx, token, fingerprint, identity.AicodeAccountTrack)
		p.ensureCachedAICodeGet(ctx, token, fingerprint, fetchLicensesPath)
	}
}

func (p *Provider) ensureCachedProjectCall(
	ctx context.Context,
	token string,
	fingerprint string,
	path string,
) {
	cacheKey := path + "\x00" + fingerprint
	now := p.now()
	if !p.lifecycle.needsFetch(cacheKey, now) {
		return
	}

	if _, err := p.projectRequest(ctx, token, fingerprint, path); err != nil {
		p.lifecycle.recordFailure(cacheKey, now)
		slog.DebugContext(
			ctx,
			"adapter.antigravity.lifecycle_project_call_failed",
			"path",
			path,
			"err",
			err,
		)

		return
	}

	p.lifecycle.recordSuccess(cacheKey, now)
}

func (p *Provider) ensureCachedAICodeGet(
	ctx context.Context,
	token string,
	fingerprint string,
	path string,
) {
	cacheKey := path + "\x00" + fingerprint
	now := p.now()
	if !p.lifecycle.needsFetch(cacheKey, now) {
		return
	}

	_, err := p.readAICode(ctx, token, p.aicodeBaseURL+path)
	if err != nil {
		p.lifecycle.recordFailure(cacheKey, now)
		slog.DebugContext(ctx, "adapter.antigravity.aicode_get_failed", "path", path, "err", err)

		return
	}

	p.lifecycle.recordSuccess(cacheKey, now)
}

func (p *Provider) readAICode(ctx context.Context, token, endpoint string) ([]byte, error) {
	headers, err := p.outboundHeaders(ctx, "")
	if err != nil {
		return nil, err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.aicode_request_failed", "err", err)

		return nil, fmt.Errorf("create AI Code configuration request: %w", err)
	}

	applyOutboundHeaders(request.Header, headers, token)
	request.Header.Del(headerContentType)

	response, err := p.client.httpClient.Do(request)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.aicode_fetch_failed", "err", err)

		return nil, fmt.Errorf("fetch AI Code configuration: %w", err)
	}

	defer func() { _ = response.Body.Close() }()

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("%w: HTTP %d", errConfigUnavailable, response.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(response.Body, maxUpstreamErrorBytes))
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.aicode_read_failed", "err", err)

		return nil, fmt.Errorf("read AI Code configuration: %w", err)
	}

	return data, nil
}

func (p *Provider) ensureTrajectoryACLs(
	ctx context.Context,
	identity WireIdentity,
	token string,
	fingerprint string,
	trajectoryID string,
) {
	if !identity.HasRequestLabels || token == "" || fingerprint == "" || trajectoryID == "" {
		return
	}

	cacheKey := writeTrajectoryAclsPath + "\x00" + fingerprint + "\x00" + trajectoryID
	now := p.now()
	if !p.lifecycle.needsFetch(cacheKey, now) {
		return
	}

	headers, err := p.outboundHeaders(ctx, "")
	if err != nil {
		p.lifecycle.recordFailure(cacheKey, now)

		return
	}

	body, err := json.Marshal(writeTrajectoryAclsRequest{TrajectoryID: trajectoryID})
	if err != nil {
		p.lifecycle.recordFailure(cacheKey, now)

		return
	}

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		p.client.baseURL+writeTrajectoryAclsPath,
		bytes.NewReader(body),
	)
	if err != nil {
		p.lifecycle.recordFailure(cacheKey, now)

		return
	}

	applyOutboundHeaders(request.Header, headers, token)

	response, err := p.client.httpClient.Do(request)
	if err != nil {
		p.lifecycle.recordFailure(cacheKey, now)
		slog.DebugContext(ctx, "adapter.antigravity.write_trajectory_acls_failed", "err", err)

		return
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxUpstreamErrorBytes))

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		p.lifecycle.recordFailure(cacheKey, now)
		slog.DebugContext(
			ctx,
			"adapter.antigravity.write_trajectory_acls_rejected",
			"status",
			response.StatusCode,
		)

		return
	}

	p.lifecycle.recordSuccess(cacheKey, now)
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
			LoginID:      "",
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
