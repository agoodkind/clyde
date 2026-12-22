package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"goodkind.io/clyde/internal/adapter/errcontract"
	"goodkind.io/clyde/internal/adapter/quota"
)

type quotaBucketID string

const (
	geminiShort      quotaBucketID = "gemini-5h"
	geminiWeekly     quotaBucketID = "gemini-weekly"
	quotaSummaryPath               = "/v1internal:retrieveUserQuotaSummary"
	fullPercent                    = 100
)

type quotaSummary struct {
	Groups []quotaGroup `json:"groups"`
}

// UsageFailure reports upstream details to the adapter error boundary.
//
// Results:
//   - status: HTTP status from Code Assist.
//   - class: provider-independent error category.
//   - code: provider error code.
//   - message: description for the caller.
func (upstream *UpstreamError) UsageFailure() (int, errcontract.UpstreamCodeClass, string, string) {
	return upstream.Status, upstream.Class, upstream.Code, upstream.Message
}

type quotaGroup struct {
	Buckets []quotaBucket `json:"buckets"`
}

type quotaBucket struct {
	ID        quotaBucketID `json:"bucketId"`
	Remaining *float64      `json:"remainingFraction"`
	ResetTime *time.Time    `json:"resetTime"`
}

// ReadUsage retrieves the current login's shared Gemini quota.
//
// Results:
//   - snapshot: current quota measurements for the Gemini model group.
//   - error: authentication, project lookup, transport or quota failure.
func (p *Provider) ReadUsage(ctx context.Context) (quota.UsageSnapshot, error) {
	token, fingerprint, err := p.authorization(ctx)
	if err != nil {
		return quota.UsageSnapshot{}, err
	}

	if token == "" || fingerprint == "" {
		return quota.UsageSnapshot{}, errMissingAuth
	}

	snapshot, err := p.usage.Read(
		ctx,
		fingerprint,
		p.now,
		func() (quota.UsageSnapshot, error) {
			data, err := p.projectRequest(ctx, token, fingerprint, quotaSummaryPath)
			if err != nil {
				return quota.UsageSnapshot{}, err
			}

			return decodeQuota(ctx, data)
		},
	)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.quota_failed", "err", err)

		return quota.UsageSnapshot{}, fmt.Errorf("read Gemini account quota: %w", err)
	}

	return snapshot, nil
}

func decodeQuota(ctx context.Context, data []byte) (quota.UsageSnapshot, error) {
	var result quotaSummary
	if err := json.Unmarshal(data, &result); err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.quota_invalid", "err", err)

		return quota.UsageSnapshot{}, fmt.Errorf("decode Code Assist quota: %w", err)
	}

	var snapshot quota.UsageSnapshot

	for _, group := range result.Groups {
		for _, bucket := range group.Buckets {
			var duration time.Duration
			switch bucket.ID {
			case geminiShort:
				duration = quota.FiveHours
			case geminiWeekly:
				duration = quota.Week
			default:
				continue
			}

			if bucket.Remaining == nil {
				return quota.UsageSnapshot{}, quota.ErrInvalidUsage
			}

			snapshot.Windows = append(
				snapshot.Windows,
				quota.UsageWindow{
					Duration:    duration,
					UsedPercent: (1 - *bucket.Remaining) * fullPercent,
					ResetsAt:    bucket.ResetTime,
				},
			)
		}
	}

	return snapshot, nil
}
