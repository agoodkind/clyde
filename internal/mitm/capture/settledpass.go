package capture

import "time"

// settledPass stores the state after a retention pass that left the hour
// files inside both limits. A later pass lists the folder only if one of
// these values changed.
type settledPass struct {
	valid  bool
	writes uint64
	hour   time.Time
	// nextExpiry is the time after which the age limit deletes the next hour
	// file. It is zero when the age limit does not apply to a file.
	nextExpiry time.Time
}

func unsettledPass() settledPass {
	return settledPass{valid: false, writes: 0, hour: time.Time{}, nextExpiry: time.Time{}}
}

// noteWrite makes the next retention pass list the hour files again.
func (s *Store) noteWrite() {
	s.writes.Add(1)
}

// newRetentionPass reads the write count before the pass lists the folder. A
// commit during the pass then starts another listing.
func (s *Store) newRetentionPass() settledPass {
	return settledPass{
		valid:      true,
		writes:     s.writes.Load(),
		hour:       s.currentHour(),
		nextExpiry: time.Time{},
	}
}

func (settled settledPass) covers(pass settledPass, now time.Time) bool {
	expired := !settled.nextExpiry.IsZero() && now.After(settled.nextExpiry)

	return settled.valid && settled.writes == pass.writes && settled.hour.Equal(pass.hour) &&
		!expired
}

// nextHourFileExpiry returns the expiry of the oldest file. The caller sorts
// the files by hour.
func (s *Store) nextHourFileExpiry(files []hourFile) time.Time {
	if s.cfg.RetentionMaxAge <= 0 || len(files) == 0 {
		return time.Time{}
	}

	return files[0].Hour.Add(time.Hour).Add(s.cfg.RetentionMaxAge)
}
