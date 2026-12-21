package codex

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/authprofile"
)

func TestCodexProfileStoreAndManagerIsolation(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	defaultToken := jwtWithExpiryForTest(t, time.Now().Add(time.Hour).Unix())
	workToken := jwtWithExpiryForTest(t, time.Now().Add(2*time.Hour).Unix())

	defaultPath := writeAuthFileForTest(
		t,
		`{
  "auth_mode": "ChatgptAuthTokens",
  "tokens": {
    "access_token": "`+defaultToken+`",
    "refresh_token": "rt-default",
    "account_id": "acct-default"
  }
}`,
	)

	// Missing named profile must fail instead of falling back to defaultPath.
	missingMgr, err := NewProfileAuthManager(defaultPath, stateDir, "work", AuthManagerOptions{})
	if err != nil {
		t.Fatalf("NewProfileAuthManager(work): %v", err)
	}

	if _, tokenErr := missingMgr.Token(t.Context()); tokenErr == nil {
		t.Fatal("expected missing named profile to fail instead of falling back to default")
	}

	workPayload := []byte(
		`{
  "auth_mode": "ChatgptAuthTokens",
  "extra_top_field": "kept",
  "tokens": {
    "access_token": "` + workToken + `",
    "refresh_token": "rt-work",
    "account_id": "acct-work"
  }
}`,
	)

	writtenPath, meta, err := WriteProfile(stateDir, "work", workPayload)
	if err != nil {
		t.Fatalf("WriteProfile(work): %v", err)
	}

	wantPath := filepath.Join(stateDir, "auth", "codex", "profiles", "work.json")
	if writtenPath != wantPath {
		t.Fatalf("profile path = %q, want %q", writtenPath, wantPath)
	}

	info, err := os.Stat(writtenPath)
	if err != nil {
		t.Fatalf("stat profile file: %v", err)
	}

	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("profile file mode = %o, want 0600", perm)
	}

	if meta.AccountID != "acct-work" || !meta.HasRefreshToken || !meta.HasAccessToken {
		t.Fatalf("unexpected profile metadata: %+v", meta)
	}

	rawSaved, err := os.ReadFile(writtenPath)
	if err != nil {
		t.Fatalf("read saved profile: %v", err)
	}

	if !strings.Contains(string(rawSaved), "extra_top_field") {
		t.Fatalf("WriteProfile dropped unknown field: %s", string(rawSaved))
	}

	defaultMgr, err := NewProfileAuthManager(
		defaultPath,
		stateDir,
		authprofile.DefaultProfile,
		AuthManagerOptions{},
	)
	if err != nil {
		t.Fatalf("NewProfileAuthManager(default): %v", err)
	}

	workMgr, err := NewProfileAuthManager(defaultPath, stateDir, "work", AuthManagerOptions{})
	if err != nil {
		t.Fatalf("NewProfileAuthManager(work): %v", err)
	}

	gotDefaultTok, err := defaultMgr.Token(t.Context())
	if err != nil || gotDefaultTok != defaultToken {
		t.Fatalf("default Token = (%q, %v), want %q", gotDefaultTok, err, defaultToken)
	}

	gotWorkTok, err := workMgr.Token(t.Context())
	if err != nil || gotWorkTok != workToken {
		t.Fatalf("work Token = (%q, %v), want %q", gotWorkTok, err, workToken)
	}

	defaultAcct, err := defaultMgr.AccountID(t.Context())
	if err != nil || defaultAcct != "acct-default" {
		t.Fatalf("default AccountID = (%q, %v), want acct-default", defaultAcct, err)
	}

	workAcct, err := workMgr.AccountID(t.Context())
	if err != nil || workAcct != "acct-work" {
		t.Fatalf("work AccountID = (%q, %v), want acct-work", workAcct, err)
	}

	listed, err := ListProfiles(stateDir)
	if err != nil || !slices.Equal(listed, []authprofile.ProfileID{"work"}) {
		t.Fatalf("ListProfiles = (%v, %v), want [work]", listed, err)
	}

	removed, err := DeleteProfile(stateDir, "work")
	if err != nil || !removed {
		t.Fatalf("DeleteProfile(work) = (%v, %v), want (true, nil)", removed, err)
	}

	// Default file must remain intact after removing the named profile.
	if _, statErr := os.Stat(defaultPath); statErr != nil {
		t.Fatalf("default auth file missing after deleting named profile: %v", statErr)
	}
}

func TestCodexProfileStoreRejectsDefaultAndInvalidProfiles(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	validPayload := []byte(`{"tokens":{"access_token":"tok"}}`)

	if _, _, err := WriteProfile(
		stateDir,
		authprofile.DefaultProfile,
		validPayload,
	); !errors.Is(err, ErrDefaultProfileImmutable) {
		t.Fatalf("WriteProfile(default) = %v, want ErrDefaultProfileImmutable", err)
	}

	if _, err := DeleteProfile(
		stateDir,
		authprofile.DefaultProfile,
	); !errors.Is(err, ErrDefaultProfileImmutable) {
		t.Fatalf("DeleteProfile(default) = %v, want ErrDefaultProfileImmutable", err)
	}

	if _, err := ProfileAuthFilePath(
		stateDir,
		"../escape",
	); !errors.Is(err, authprofile.ErrInvalidProfileID) {
		t.Fatalf("ProfileAuthFilePath(invalid) = %v, want ErrInvalidProfileID", err)
	}

	if _, _, err := WriteProfile(
		stateDir,
		"work",
		[]byte(`{"tokens":{}}`),
	); !errors.Is(err, ErrMissingCodexAccessToken) {
		t.Fatalf("WriteProfile(missing token) = %v, want ErrMissingCodexAccessToken", err)
	}
}
