// Package quota defines account usage independently of provider protocols.
package quota

import (
	"context"
	"errors"
	"math"
	"time"
)

const (
	// FiveHours identifies the short account window.
	FiveHours = 5 * time.Hour
	// Week identifies the seven-day account window.
	Week       = 7 * 24 * time.Hour
	maxPercent = 100
)

// UsageReader is an optional capability of a registered provider.
type UsageReader interface {
	ReadUsage(ctx context.Context) (UsageSnapshot, error)
}

// UsageSnapshot reports the limits for the selected login.
type UsageSnapshot struct {
	Windows []UsageWindow
}

// UsageWindow measures consumption over one quota period.
type UsageWindow struct {
	Duration    time.Duration
	UsedPercent float64
	ResetsAt    *time.Time
}

// ErrInvalidUsage indicates a missing, invalid or expired quota measurement.
var ErrInvalidUsage = errors.New("provider did not return valid current quota windows")

// Valid checks that every measurement belongs to a current window.
//
// Results:
//   - valid: true for distinct, unexpired periods with usage from 0 to 100.
func (s UsageSnapshot) Valid(now time.Time) bool {
	if len(s.Windows) == 0 {
		return false
	}

	periods := make(map[time.Duration]bool, len(s.Windows))
	for _, window := range s.Windows {
		if window.Duration <= 0 || periods[window.Duration] || math.IsNaN(window.UsedPercent) ||
			window.UsedPercent < 0 || window.UsedPercent > maxPercent {
			return false
		}

		periods[window.Duration] = true

		if window.ResetsAt != nil && !window.ResetsAt.After(now) {
			return false
		}
	}

	return true
}
