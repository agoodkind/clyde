package authprofile_test

import (
	"slices"
	"testing"
	"time"

	"goodkind.io/clyde/internal/authprofile"
)

func TestCooldownTrackerQuotaIsPerModelAndAuthIsPerProfile(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 23, 21, 0, 0, 0, time.UTC)
	tracker := authprofile.NewCooldownTracker(func() time.Time { return now })

	profiles := []authprofile.ProfileID{"turnsandcolds", "default"}
	tracker.RecordQuotaCooldown(
		"antigravity",
		"turnsandcolds",
		"gemini-2.5-pro",
		now.Add(5*time.Minute),
	)

	gotPro := tracker.SelectCandidates("antigravity", profiles, "gemini-2.5-pro")
	if !slices.Equal(gotPro, []authprofile.ProfileID{"default"}) {
		t.Fatalf("SelectCandidates(pro) = %v, want [default]", gotPro)
	}

	gotFlash := tracker.SelectCandidates("antigravity", profiles, "gemini-2.5-flash")
	if !slices.Equal(gotFlash, profiles) {
		t.Fatalf("SelectCandidates(flash) = %v, want %v", gotFlash, profiles)
	}

	tracker.RecordAuthCooldown("antigravity", "turnsandcolds", now.Add(5*time.Minute))

	gotFlashAfterAuth := tracker.SelectCandidates("antigravity", profiles, "gemini-2.5-flash")
	if !slices.Equal(gotFlashAfterAuth, []authprofile.ProfileID{"default"}) {
		t.Fatalf("SelectCandidates(flash after auth) = %v, want [default]", gotFlashAfterAuth)
	}

	now = now.Add(6 * time.Minute)

	gotExpired := tracker.SelectCandidates("antigravity", profiles, "gemini-2.5-pro")
	if !slices.Equal(gotExpired, profiles) {
		t.Fatalf("SelectCandidates(after expiry) = %v, want %v", gotExpired, profiles)
	}
}

func TestCooldownTrackerAllCooledDownPicksEarliestExpiryAndTiesByOrder(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 23, 21, 0, 0, 0, time.UTC)
	tracker := authprofile.NewCooldownTracker(func() time.Time { return now })

	profiles := []authprofile.ProfileID{"first", "second", "third"}
	tracker.RecordQuotaCooldown("antigravity", "first", "gemini-2.5-pro", now.Add(10*time.Minute))
	tracker.RecordQuotaCooldown("antigravity", "second", "gemini-2.5-pro", now.Add(2*time.Minute))
	tracker.RecordQuotaCooldown("antigravity", "third", "gemini-2.5-pro", now.Add(2*time.Minute))

	got := tracker.SelectCandidates("antigravity", profiles, "gemini-2.5-pro")
	if !slices.Equal(got, []authprofile.ProfileID{"second"}) {
		t.Fatalf("SelectCandidates(all cooled) = %v, want [second]", got)
	}

	tracker.Clear("antigravity", "first", "gemini-2.5-pro")

	gotAfterClear := tracker.SelectCandidates("antigravity", profiles, "gemini-2.5-pro")
	if !slices.Equal(gotAfterClear, []authprofile.ProfileID{"first"}) {
		t.Fatalf("SelectCandidates(after clear) = %v, want [first]", gotAfterClear)
	}
}

func TestCooldownTrackerNeverSelectsSuspendedProfile(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 23, 21, 0, 0, 0, time.UTC)
	tracker := authprofile.NewCooldownTracker(func() time.Time { return now })

	profiles := []authprofile.ProfileID{"turnsandcolds", "default"}
	tracker.RecordQuotaCooldown(
		"antigravity",
		"turnsandcolds",
		"gemini-4-neon-high",
		now.Add(5*time.Hour),
	)
	tracker.RecordSuspended("antigravity", "default", "TOS_VIOLATION")

	got := tracker.SelectCandidates("antigravity", profiles, "gemini-4-neon-high")
	if !slices.Equal(got, []authprofile.ProfileID{"turnsandcolds"}) {
		t.Fatalf("SelectCandidates = %v, want [turnsandcolds]", got)
	}

	tracker.RecordSuspended("antigravity", "turnsandcolds", "TOS_VIOLATION")

	gotAllSuspended := tracker.SelectCandidates("antigravity", profiles, "gemini-4-neon-high")
	if len(gotAllSuspended) != 0 {
		t.Fatalf("SelectCandidates(all suspended) = %v, want nil", gotAllSuspended)
	}
}
