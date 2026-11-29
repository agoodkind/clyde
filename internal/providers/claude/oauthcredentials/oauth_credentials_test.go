//go:build clyde_unit

package oauthcredentials

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadCandidates_ReadsFileCredential(t *testing.T) {
	dir := t.TempDir()
	writeTestCredentials(
		t,
		dir,
		&Tokens{
			AccessToken:  "access-file-secret",
			RefreshToken: "refresh-file-secret",
			ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
			Scopes:       []string{"user:profile", "user:inference"},
		},
	)

	results := ReadCandidates(
		context.Background(),
		ReadOptions{
			CredentialsDir: dir,
			Now:            time.Now(),
		},
	)
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}

	result := results[0]
	if result.Source != SourceFile {
		t.Fatalf("source = %q, want %q", result.Source, SourceFile)
	}

	if result.Err != nil {
		t.Fatalf("read err = %v, want nil", result.Err)
	}

	if !result.Present || result.Tokens == nil {
		t.Fatalf(
			"present = %t tokens nil = %t, want present tokens",
			result.Present,
			result.Tokens == nil,
		)
	}

	if !result.Metadata.AccessTokenPresent || !result.Metadata.RefreshTokenPresent {
		t.Fatalf("metadata token presence = %+v, want both true", result.Metadata)
	}

	if result.Metadata.Fingerprint == "" {
		t.Fatal("fingerprint is empty")
	}
}

func TestReadCandidatesPreservesDirectorySelectionWithAmbientClaudeRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "ambient"))

	for _, directory := range []string{
		ResolveDirectory(home, ""),
		ResolveDirectory(home, "~/explicit"),
		os.Getenv("CLAUDE_CONFIG_DIR"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}

		writeTestCredentials(
			t,
			directory,
			&Tokens{AccessToken: "fixture-token", SubscriptionType: filepath.Base(directory)},
		)
	}

	for _, scenario := range []struct{ name, directory, want string }{
		{"default", "", ".claude"},
		{"explicit", ResolveDirectory(home, "~/explicit"), "explicit"},
		{"configured", ResolveDirectory(home, os.Getenv("CLAUDE_CONFIG_DIR")), "ambient"},
	} {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				results := ReadCandidates(
					t.Context(),
					ReadOptions{CredentialsDir: scenario.directory, Platform: "linux"},
				)
				if len(results) != 1 || results[0].Err != nil || results[0].Tokens == nil {
					t.Fatal("expected the selected file credential")
				}

				if results[0].Tokens.SubscriptionType != scenario.want {
					t.Fatalf(
						"selected directory marker = %q, want %q",
						results[0].Tokens.SubscriptionType,
						scenario.want,
					)
				}
			},
		)
	}
}

func TestReadCandidates_DarwinKeychainPolicyDoesNotFallBackToFile(t *testing.T) {
	dir := t.TempDir()
	writeTestCredentials(
		t,
		dir,
		&Tokens{
			AccessToken:  "access-file-secret",
			RefreshToken: "refresh-file-secret",
			ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		},
	)

	// Use a unique test-only service that is guaranteed to be absent from the
	// real keychain so the darwin reader returns Present=false; on non-darwin
	// the keychain stub returns Present=false unconditionally. Either way the
	// darwin policy must NOT fall back to the .credentials.json file.
	service := "io.goodkind.clyde-test-missing-" + t.Name()
	results := ReadCandidates(
		context.Background(),
		ReadOptions{
			CredentialsDir:  dir,
			KeychainService: service,
			Platform:        "darwin",
			Now:             time.Now(),
		},
	)

	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}

	result := results[0]
	if result.Source != SourceKeychain {
		t.Fatalf("source = %q, want %q", result.Source, SourceKeychain)
	}

	if result.Err != nil {
		t.Fatalf("read err = %v, want nil for missing keychain item", result.Err)
	}

	if result.Present || result.Tokens != nil {
		t.Fatal("missing keychain item fell back to a file credential")
	}
}

func TestReadCandidates_LinuxPolicyUsesFileEvenWithKeychainService(t *testing.T) {
	dir := t.TempDir()
	writeTestCredentials(
		t,
		dir,
		&Tokens{
			AccessToken:  "access-file-secret",
			RefreshToken: "refresh-file-secret",
			ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		},
	)

	results := ReadCandidates(
		context.Background(),
		ReadOptions{
			CredentialsDir:  dir,
			KeychainService: "Claude Code-credentials",
			Platform:        "linux",
			Now:             time.Now(),
		},
	)

	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}

	result := results[0]
	if result.Source != SourceFile {
		t.Fatalf("source = %q, want %q", result.Source, SourceFile)
	}

	if result.Err != nil {
		t.Fatalf("read err = %v, want nil", result.Err)
	}

	if result.Tokens == nil || result.Tokens.AccessToken != "access-file-secret" {
		t.Fatal("tokens did not match the file credential")
	}
}

func writeTestCredentials(t *testing.T, dir string, tokens *Tokens) {
	t.Helper()
	encoded, err := json.Marshal(
		struct {
			ClaudeAIOauth *Tokens `json:"claudeAiOauth"`
		}{
			ClaudeAIOauth: tokens,
		},
	)
	if err != nil {
		t.Fatalf("marshal test credentials: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), encoded, 0o600); err != nil {
		t.Fatalf("write test credentials: %v", err)
	}
}
