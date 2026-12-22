package openai

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"time"

	"goodkind.io/clyde/internal/adapter/quota"
)

type usageLimitsResponse struct {
	RateLimits usageLimits `json:"rateLimits"`
}

type usageLimits struct {
	Primary   *usageLimitWindow `json:"primary"`
	Secondary *usageLimitWindow `json:"secondary"`
}

type usageLimitWindow struct {
	UsedPercent        int    `json:"usedPercent"`
	WindowDurationMins int64  `json:"windowDurationMins"`
	ResetsAt           *int64 `json:"resetsAt"`
}

// MarshalUsageLimits encodes Codex account quota windows.
//
// Results:
//   - body: JSON with the available five-hour and weekly windows.
//   - error: invalid, duplicate, or unsupported quota window.
func MarshalUsageLimits(snapshot quota.UsageSnapshot, now time.Time) (json.RawMessage, error) {
	if !snapshot.Valid(now) {
		return nil, quota.ErrInvalidUsage
	}

	var limits usageLimits

	for _, measurement := range snapshot.Windows {
		window := &usageLimitWindow{
			UsedPercent:        int(math.Round(measurement.UsedPercent)),
			WindowDurationMins: int64(measurement.Duration / time.Minute),
			ResetsAt:           nil,
		}
		if measurement.ResetsAt != nil {
			reset := measurement.ResetsAt.Unix()
			window.ResetsAt = &reset
		}

		if measurement.Duration == quota.FiveHours {
			limits.Primary = window

			continue
		}

		if measurement.Duration != quota.Week {
			return nil, quota.ErrInvalidUsage
		}

		limits.Secondary = window
	}

	data, err := json.Marshal(usageLimitsResponse{RateLimits: limits})
	if err != nil {
		slog.Warn("adapter.account_limits.marshal_failed", "err", err)

		return nil, fmt.Errorf("marshal account limits: %w", err)
	}

	return data, nil
}
