package anthropic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/errcontract"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/quota"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/mitm/capture"
)

const (
	usagePath     = "/api/oauth/usage"
	maxUsageBytes = 1 << 20
)

var errUsageConfig = errors.New(
	"configure the Anthropic messages origin, HTTP client and OAuth identity to read usage",
)

type usageClient struct {
	auth        provider.AuthLookup
	client      *http.Client
	messagesURL string
	beta        string
	userAgent   string
	store       *capture.Store
	now         func() time.Time
	cache       quota.Cache
}

func newUsageClient(deps provider.Deps, store *capture.Store) *usageClient {
	if deps.HTTPClient == nil {
		return nil
	}

	client := *deps.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	now := deps.Now
	if now == nil {
		now = clock.Now
	}

	return &usageClient{
		auth:        deps.Auth,
		client:      &client,
		messagesURL: deps.Config.Anthropic.OAuth.MessagesURL,
		beta:        deps.Config.Anthropic.OAuth.AnthropicBeta,
		userAgent:   deps.Config.ClientIdentity.UserAgent,
		store:       store,
		now:         now,
		cache:       quota.Cache{},
	}
}

// ReadUsage reads account-wide limits for the listener's selected Claude login.
//
// Results:
//   - snapshot: account usage percentages and reset times.
//   - error: configuration, login, transport or quota failure.
func (p *Provider) ReadUsage(ctx context.Context) (quota.UsageSnapshot, error) {
	reader := p.usage
	if reader == nil || reader.beta == "" || reader.userAgent == "" {
		return quota.UsageSnapshot{}, errUsageConfig
	}

	if reader.auth == nil {
		return quota.UsageSnapshot{}, provider.ErrAuthMissing
	}

	token, err := reader.auth.Token(ctx)
	if err != nil {
		return quota.UsageSnapshot{}, fmt.Errorf("resolve Claude usage login: %w", err)
	}

	if strings.TrimSpace(token) == "" {
		return quota.UsageSnapshot{}, provider.ErrAuthMissing
	}

	digest := sha256.Sum256([]byte(token))
	snapshot, err := reader.cache.Read(
		ctx,
		hex.EncodeToString(digest[:]),
		reader.now,
		func() (quota.UsageSnapshot, error) {
			return reader.fetch(ctx, token)
		},
	)
	if err != nil {
		p.log.WarnContext(ctx, "adapter.anthropic.quota_failed")

		return quota.UsageSnapshot{}, fmt.Errorf("read Claude account quota: %w", err)
	}

	return snapshot, nil
}

func (u *usageClient) fetch(ctx context.Context, token string) (quota.UsageSnapshot, error) {
	origin, err := url.Parse(u.messagesURL)
	if err != nil || origin.Hostname() == "" || origin.User != nil {
		return quota.UsageSnapshot{}, errUsageConfig
	}

	local := origin.Hostname() == "localhost" || origin.Hostname() == "::1"
	localHTTP := origin.Scheme == "http" && local
	if origin.Scheme != "https" && !localHTTP {
		return quota.UsageSnapshot{}, errUsageConfig
	}

	endpoint := origin.ResolveReference(&url.URL{Path: usagePath})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return quota.UsageSnapshot{}, fmt.Errorf("build Claude quota request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Anthropic-Beta", u.beta)
	req.Header.Set("User-Agent", u.userAgent)
	req.Header.Set("Accept", "application/json")

	started := clock.Now()
	resp, err := u.client.Do(req)
	if err != nil {
		slog.WarnContext(ctx, "adapter.anthropic.quota_request_failed")

		return quota.UsageSnapshot{}, fmt.Errorf("send Claude quota request: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageBytes+1))
	if err != nil {
		return quota.UsageSnapshot{}, fmt.Errorf("read Claude quota response: %w", err)
	}

	if len(data) > maxUsageBytes {
		return quota.UsageSnapshot{}, quota.ErrInvalidUsage
	}

	u.captureUsage(ctx, req, resp, data, started)
	if resp.StatusCode != http.StatusOK {
		var reply ErrorEnvelope
		if err := json.Unmarshal(data, &reply); err != nil {
			slog.WarnContext(
				ctx,
				"adapter.anthropic.quota_error_invalid",
				"status",
				resp.StatusCode,
			)
			reply.Error.Message = ""
		}

		return quota.UsageSnapshot{}, &usageHTTPError{
			status:  resp.StatusCode,
			message: strings.ReplaceAll(reply.Error.Message, token, "[REDACTED]"),
		}
	}

	return decodeUsage(ctx, data)
}

type usageHTTPError struct {
	status  int
	message string
}

func (e *usageHTTPError) Error() string {
	if e.message != "" {
		return e.message
	}

	return fmt.Sprintf(
		"Claude account usage request failed: HTTP %d %s",
		e.status,
		http.StatusText(e.status),
	)
}

func (e *usageHTTPError) UsageFailure() (int, errcontract.UpstreamCodeClass, string, string) {
	status := e.status
	class := errcontract.UpstreamClassServerError
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		class = errcontract.UpstreamClassAuth
	case status == http.StatusTooManyRequests:
		class = errcontract.UpstreamClassRateLimit
	case status >= http.StatusBadRequest && status < http.StatusInternalServerError:
		class = errcontract.UpstreamClassInvalidRequest
	}

	return status, class, "", e.Error()
}

type accountUsage struct {
	FiveHour *accountWindow `json:"five_hour"`
	SevenDay *accountWindow `json:"seven_day"`
}

type accountWindow struct {
	Utilization *float64   `json:"utilization"`
	Precise     *float64   `json:"utilization_precise"`
	ResetsAt    *time.Time `json:"resets_at"`
}

func decodeUsage(ctx context.Context, data []byte) (quota.UsageSnapshot, error) {
	var usage accountUsage
	if err := json.Unmarshal(data, &usage); err != nil {
		slog.WarnContext(ctx, "adapter.anthropic.quota_invalid")

		return quota.UsageSnapshot{}, fmt.Errorf("decode Claude usage: %w", err)
	}

	var snapshot quota.UsageSnapshot

	for _, entry := range []struct {
		window   *accountWindow
		duration time.Duration
	}{
		{usage.FiveHour, quota.FiveHours},
		{usage.SevenDay, quota.Week},
	} {
		window := entry.window
		if window == nil {
			continue
		}

		used := window.Utilization
		if used == nil {
			used = window.Precise
		}

		if used == nil {
			return quota.UsageSnapshot{}, quota.ErrInvalidUsage
		}

		snapshot.Windows = append(
			snapshot.Windows,
			quota.UsageWindow{
				Duration:    entry.duration,
				UsedPercent: *used,
				ResetsAt:    window.ResetsAt,
			},
		)
	}

	return snapshot, nil
}
