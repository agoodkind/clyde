package oauthcredentials

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"goodkind.io/clyde/internal/authprofile"
)

func TestWriteProfileDocumentAtomicAndPreservesAccountUUID(t *testing.T) {
	stateDir := t.TempDir()
	profile := authprofile.ProfileID("work")

	initialDoc := &Document{
		ClaudeAIOauth: &Tokens{
			AccessToken:      "test-access-token-1",
			RefreshToken:     "test-refresh-token-1",
			ExpiresAt:        1760000000000,
			Scopes:           []string{"user:profile", "user:inference"},
			SubscriptionType: "max",
			RateLimitTier:    "default_claude_max_20x",
		},
		AccountUUID: "  11111111-2222-3333-4444-555555555555  ",
	}

	writtenPath, err := WriteProfileDocument(stateDir, profile, initialDoc)
	if err != nil {
		t.Fatalf("WriteProfileDocument() error = %v", err)
	}

	info, err := os.Stat(writtenPath)
	if err != nil {
		t.Fatalf("stat written profile: %v", err)
	}

	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("profile file mode = %#o, want %#o", got, 0o600)
	}

	dirInfo, err := os.Stat(filepath.Dir(writtenPath))
	if err != nil {
		t.Fatalf("stat profile dir: %v", err)
	}

	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("profile dir mode = %#o, want %#o", got, 0o700)
	}

	loaded, found, err := ReadProfile(stateDir, profile)
	if err != nil {
		t.Fatalf("ReadProfile() error = %v", err)
	}

	if !found || loaded == nil || loaded.ClaudeAIOauth == nil {
		t.Fatalf("ReadProfile() found=%t loaded=%+v, want present document", found, loaded)
	}

	if loaded.AccountUUID != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf(
			"AccountUUID = %q, want %q",
			loaded.AccountUUID,
			"11111111-2222-3333-4444-555555555555",
		)
	}

	assertTokensEqual(t, loaded.ClaudeAIOauth, initialDoc.ClaudeAIOauth)

	updatedDoc := &Document{
		ClaudeAIOauth: &Tokens{
			AccessToken:      "test-access-token-2",
			RefreshToken:     "test-refresh-token-2",
			ExpiresAt:        1760003600000,
			Scopes:           []string{"user:profile", "user:inference"},
			SubscriptionType: "max",
			RateLimitTier:    "default_claude_max_20x",
		},
		AccountUUID: "11111111-2222-3333-4444-555555555555",
	}

	updatedPath, err := WriteProfileDocument(stateDir, profile, updatedDoc)
	if err != nil {
		t.Fatalf("WriteProfileDocument() overwrite error = %v", err)
	}

	if updatedPath != writtenPath {
		t.Fatalf("overwrite path = %q, want %q", updatedPath, writtenPath)
	}

	reloaded, found, err := ReadProfile(stateDir, profile)
	if err != nil || !found || reloaded == nil {
		t.Fatalf("ReadProfile() after overwrite found=%t err=%v", found, err)
	}

	assertTokensEqual(t, reloaded.ClaudeAIOauth, updatedDoc.ClaudeAIOauth)

	if reloaded.AccountUUID != updatedDoc.AccountUUID {
		t.Fatalf(
			"AccountUUID after overwrite = %q, want %q",
			reloaded.AccountUUID,
			updatedDoc.AccountUUID,
		)
	}

	assertOnlyProfileFileInDir(t, filepath.Dir(writtenPath), filepath.Base(writtenPath))

	for _, invalid := range []*Document{
		nil,
		{ClaudeAIOauth: nil, AccountUUID: "11111111-2222-3333-4444-555555555555"},
		{ClaudeAIOauth: &Tokens{AccessToken: "   "}},
	} {
		_, writeErr := WriteProfileDocument(stateDir, profile, invalid)
		if !errors.Is(writeErr, ErrMissingAccessToken) {
			t.Fatalf(
				"WriteProfileDocument(invalid) error = %v, want %v",
				writeErr,
				ErrMissingAccessToken,
			)
		}
	}
}

func TestWriteProfileDocumentRejectsDefaultProfile(t *testing.T) {
	stateDir := t.TempDir()
	doc := &Document{
		ClaudeAIOauth: &Tokens{
			AccessToken:  "test-access-token",
			RefreshToken: "test-refresh-token",
			ExpiresAt:    1760000000000,
		},
		AccountUUID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	}

	writtenPath, err := WriteProfileDocument(stateDir, authprofile.DefaultProfile, doc)
	if !errors.Is(err, ErrDefaultProfileImmutable) {
		t.Fatalf(
			"WriteProfileDocument(default) error = %v, want %v",
			err,
			ErrDefaultProfileImmutable,
		)
	}

	if writtenPath != "" {
		t.Fatalf("WriteProfileDocument(default) path = %q, want empty", writtenPath)
	}
}

func TestWriteProfileFileAtomicAndPreservesAccountUUID(t *testing.T) {
	rootDir := t.TempDir()
	profilePath := filepath.Join(rootDir, "auth", "anthropic", "profiles", "secondary.json")

	initialDoc := &Document{
		ClaudeAIOauth: &Tokens{
			AccessToken:      "test-initial-access",
			RefreshToken:     "test-initial-refresh",
			ExpiresAt:        1760000000000,
			Scopes:           []string{"user:profile", "user:inference"},
			SubscriptionType: "pro",
			RateLimitTier:    "default_claude_pro",
		},
		AccountUUID: "  aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee  ",
	}

	if err := WriteProfileFile(profilePath, initialDoc); err != nil {
		t.Fatalf("WriteProfileFile() initial error = %v", err)
	}

	dirInfo, err := os.Stat(filepath.Dir(profilePath))
	if err != nil {
		t.Fatalf("stat parent dir: %v", err)
	}

	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("parent dir mode = %#o, want %#o", got, 0o700)
	}

	// Replace the existing file with refreshed tokens and verify permissions,
	// atomic replacement, and preserved AccountUUID.
	refreshedDoc := &Document{
		ClaudeAIOauth: &Tokens{
			AccessToken:      "test-refreshed-access",
			RefreshToken:     "test-refreshed-refresh",
			ExpiresAt:        1760007200000,
			Scopes:           []string{"user:profile", "user:inference"},
			SubscriptionType: "pro",
			RateLimitTier:    "default_claude_pro",
		},
		AccountUUID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	}

	if err := WriteProfileFile(profilePath, refreshedDoc); err != nil {
		t.Fatalf("WriteProfileFile() replace error = %v", err)
	}

	fileInfo, err := os.Stat(profilePath)
	if err != nil {
		t.Fatalf("stat profile file: %v", err)
	}

	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("profile file mode = %#o, want %#o", got, 0o600)
	}

	raw, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatalf("read profile file: %v", err)
	}

	var loaded Document
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatalf("unmarshal profile file: %v", err)
	}

	if loaded.AccountUUID != "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
		t.Fatalf(
			"AccountUUID = %q, want %q",
			loaded.AccountUUID,
			"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		)
	}

	assertTokensEqual(t, loaded.ClaudeAIOauth, refreshedDoc.ClaudeAIOauth)
	assertOnlyProfileFileInDir(t, filepath.Dir(profilePath), filepath.Base(profilePath))

	if err := WriteProfileFile("   ", refreshedDoc); !errors.Is(err, ErrEmptyProfilePath) {
		t.Fatalf("WriteProfileFile(empty path) error = %v, want %v", err, ErrEmptyProfilePath)
	}

	for _, invalid := range []*Document{
		nil,
		{ClaudeAIOauth: nil, AccountUUID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"},
		{ClaudeAIOauth: &Tokens{AccessToken: "  "}},
	} {
		writeErr := WriteProfileFile(profilePath, invalid)
		if !errors.Is(writeErr, ErrMissingAccessToken) {
			t.Fatalf(
				"WriteProfileFile(invalid doc) error = %v, want %v",
				writeErr,
				ErrMissingAccessToken,
			)
		}
	}
}

func assertTokensEqual(t *testing.T, got, want *Tokens) {
	t.Helper()

	if got == nil || want == nil {
		t.Fatalf("tokens mismatch: got=%+v want=%+v", got, want)
	}

	if got.AccessToken != want.AccessToken ||
		got.RefreshToken != want.RefreshToken ||
		got.ExpiresAt != want.ExpiresAt ||
		got.SubscriptionType != want.SubscriptionType ||
		got.RateLimitTier != want.RateLimitTier ||
		!slices.Equal(got.Scopes, want.Scopes) {
		t.Fatalf("tokens = %+v, want %+v", got, want)
	}
}

func assertOnlyProfileFileInDir(t *testing.T, dir, expectedName string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}

	if len(entries) != 1 || entries[0].Name() != expectedName {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}

		t.Fatalf("dir %s entries = %v, want [%s]", dir, names, expectedName)
	}
}
