package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/gklog/correlation"
)

type projectRequest struct {
	Project string `json:"project"`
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
