package oauthcredentials_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/providers/antigravity/oauthcredentials"
)

func TestManagedDocumentWriteReadAndRemove(t *testing.T) {
	stateDir := t.TempDir()
	expiry := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	doc := oauthcredentials.Document{
		Token: &oauthcredentials.Token{
			AccessToken:  "managed-access",
			TokenType:    "Bearer",
			RefreshToken: "managed-refresh",
			Expiry:       expiry,
		},
		AuthMethod:     "oauth",
		ClientIDSHA256: oauthcredentials.ClientIDDigest("fixture-client-id"),
		Email:          "user@example.com",
		ProjectID:      "fixture-project",
	}

	writtenPath, err := oauthcredentials.WriteManagedDocument(stateDir, doc)
	if err != nil {
		t.Fatalf("WriteManagedDocument: %v", err)
	}

	info, err := os.Stat(writtenPath)
	if err != nil {
		t.Fatalf("stat managed token: %v", err)
	}

	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("managed token permissions = %o, want 0600", mode)
	}

	fallbackPath := filepath.Join(t.TempDir(), "fallback.json")
	fallbackJSON := `{"token":{"access_token":"fallback-access","refresh_token":"fallback-refresh"}}`
	if err := os.WriteFile(fallbackPath, []byte(fallbackJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	source, err := oauthcredentials.NewSourceWithOptions(oauthcredentials.SourceOptions{
		ConfiguredFile: fallbackPath,
		Platform:       "linux",
		StateDir:       stateDir,
		ClientID:       "fixture-client-id",
	})
	if err != nil {
		t.Fatalf("NewSourceWithOptions: %v", err)
	}

	loaded, label, err := source.Inspect(t.Context())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}

	if label != oauthcredentials.ManagedSourceLabel {
		t.Fatalf("source label = %q, want %q", label, oauthcredentials.ManagedSourceLabel)
	}

	if loaded.Token.AccessToken != "managed-access" || loaded.Email != "user@example.com" ||
		loaded.ProjectID != "fixture-project" {
		t.Fatalf("loaded document = %+v", loaded)
	}

	mismatchedSource, err := oauthcredentials.NewSourceWithOptions(oauthcredentials.SourceOptions{
		ConfiguredFile: fallbackPath,
		Platform:       "linux",
		StateDir:       stateDir,
		ClientID:       "different-client-id",
	})
	if err != nil {
		t.Fatalf("NewSourceWithOptions mismatch: %v", err)
	}

	fallbackDoc, fallbackLabel, err := mismatchedSource.Inspect(t.Context())
	if err != nil {
		t.Fatalf("Inspect with mismatched client ID: %v", err)
	}

	if fallbackLabel == oauthcredentials.ManagedSourceLabel ||
		fallbackDoc.Token.AccessToken != "fallback-access" {
		t.Fatalf(
			"mismatched client ID did not fall back: label=%q doc=%+v",
			fallbackLabel,
			fallbackDoc,
		)
	}

	removed, err := oauthcredentials.RemoveManagedDocument(stateDir)
	if err != nil || !removed {
		t.Fatalf("RemoveManagedDocument first = (%v, %v), want (true, nil)", removed, err)
	}

	removedAgain, err := oauthcredentials.RemoveManagedDocument(stateDir)
	if err != nil || removedAgain {
		t.Fatalf("RemoveManagedDocument second = (%v, %v), want (false, nil)", removedAgain, err)
	}
}

func TestManagedProfileIsolationPermissionsAndList(t *testing.T) {
	stateDir := t.TempDir()
	expiry := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	defaultPath, err := oauthcredentials.WriteManagedProfileDocument(
		stateDir,
		authprofile.DefaultProfile,
		oauthcredentials.Document{
			Token: &oauthcredentials.Token{
				AccessToken:  "default-access",
				TokenType:    "Bearer",
				RefreshToken: "default-refresh",
				Expiry:       expiry,
			},
			AuthMethod:     "oauth",
			ClientIDSHA256: oauthcredentials.ClientIDDigest("fixture-client-id"),
			Email:          "default@example.com",
			ProjectID:      "default-project",
		},
	)
	if err != nil {
		t.Fatalf("write default profile: %v", err)
	}

	wantDefaultPath := filepath.Join(stateDir, "antigravity", "oauth-token.json")
	if defaultPath != wantDefaultPath {
		t.Fatalf("default path = %q, want %q", defaultPath, wantDefaultPath)
	}

	workPath, err := oauthcredentials.WriteManagedProfileDocument(
		stateDir,
		"work",
		oauthcredentials.Document{
			Token: &oauthcredentials.Token{
				AccessToken:  "work-access",
				TokenType:    "Bearer",
				RefreshToken: "work-refresh",
				Expiry:       expiry,
			},
			AuthMethod:     "oauth",
			ClientIDSHA256: oauthcredentials.ClientIDDigest("fixture-client-id"),
			Email:          "work@example.com",
			ProjectID:      "work-project",
		},
	)
	if err != nil {
		t.Fatalf("write work profile: %v", err)
	}

	wantWorkPath := filepath.Join(stateDir, "auth", "antigravity", "profiles", "work.json")
	if workPath != wantWorkPath {
		t.Fatalf("work path = %q, want %q", workPath, wantWorkPath)
	}

	fileInfo, err := os.Stat(workPath)
	if err != nil {
		t.Fatalf("stat work profile: %v", err)
	}

	if mode := fileInfo.Mode().Perm(); mode != 0o600 {
		t.Fatalf("work profile file mode = %o, want 0600", mode)
	}

	dirInfo, err := os.Stat(filepath.Dir(workPath))
	if err != nil {
		t.Fatalf("stat work profile dir: %v", err)
	}

	if mode := dirInfo.Mode().Perm(); mode != 0o700 {
		t.Fatalf("work profile dir mode = %o, want 0700", mode)
	}

	fallbackPath := filepath.Join(t.TempDir(), "fallback.json")
	fallbackJSON := `{"token":{"access_token":"fallback-access","refresh_token":"fallback-refresh"}}`
	if err := os.WriteFile(fallbackPath, []byte(fallbackJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	workSource, err := oauthcredentials.NewSourceWithOptions(oauthcredentials.SourceOptions{
		ConfiguredFile: fallbackPath,
		Platform:       "linux",
		StateDir:       stateDir,
		ClientID:       "fixture-client-id",
		Profile:        "work",
	})
	if err != nil {
		t.Fatalf("NewSourceWithOptions work: %v", err)
	}

	workDoc, workLabel, err := workSource.Inspect(t.Context())
	if err != nil {
		t.Fatalf("Inspect work: %v", err)
	}

	if workLabel != "clyde:work" || workDoc.Token.AccessToken != "work-access" {
		t.Fatalf("work inspect = (%q, %+v)", workLabel, workDoc)
	}

	// Absent named profile must not fall back to configured file or default.
	missingSource, err := oauthcredentials.NewSourceWithOptions(oauthcredentials.SourceOptions{
		ConfiguredFile: fallbackPath,
		Platform:       "linux",
		StateDir:       stateDir,
		ClientID:       "fixture-client-id",
		Profile:        "personal",
	})
	if err != nil {
		t.Fatalf("NewSourceWithOptions personal: %v", err)
	}

	if _, _, err := missingSource.Inspect(t.Context()); err == nil {
		t.Fatal("missing named profile unexpectedly fell back to another credential store")
	}

	listed, err := oauthcredentials.ListManagedProfiles(stateDir)
	if err != nil {
		t.Fatalf("ListManagedProfiles: %v", err)
	}

	wantListed := []authprofile.ProfileID{authprofile.DefaultProfile, "work"}
	if !slices.Equal(listed, wantListed) {
		t.Fatalf("ListManagedProfiles = %v, want %v", listed, wantListed)
	}

	for _, invalid := range []authprofile.ProfileID{"../escape", "UPPER", "has/slash"} {
		if _, err := oauthcredentials.ManagedProfileTokenPath(stateDir, invalid); !errors.Is(
			err,
			authprofile.ErrInvalidProfileID,
		) {
			t.Fatalf("ManagedProfileTokenPath(%q) = %v, want ErrInvalidProfileID", invalid, err)
		}
	}

	removed, err := oauthcredentials.RemoveManagedProfileDocument(stateDir, "work")
	if err != nil || !removed {
		t.Fatalf("RemoveManagedProfileDocument work = (%v, %v)", removed, err)
	}

	listedAfter, err := oauthcredentials.ListManagedProfiles(stateDir)
	if err != nil {
		t.Fatalf("ListManagedProfiles after delete: %v", err)
	}

	if !slices.Equal(listedAfter, []authprofile.ProfileID{authprofile.DefaultProfile}) {
		t.Fatalf("ListManagedProfiles after delete = %v, want [default]", listedAfter)
	}
}
