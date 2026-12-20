package oauthcredentials_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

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
