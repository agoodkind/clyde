package oauthcredentials

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

	results := ReadCandidates(
		context.Background(),
		ReadOptions{
			CredentialsDir:  dir,
			KeychainService: "io.goodkind.clyde-test-missing",
			Platform:        "darwin",
			Now:             time.Now(),
			KeychainRunner:  scriptedKeychain(t, map[string]KeychainCommandResult{}),
			CurrentUsername: func() string { return "test-user" },
		},
	)

	if len(results) == 0 {
		t.Fatal("no results")
	}

	for _, result := range results {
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
}

func TestReadCandidates_DarwinReadsUserAndDefaultKeychainItems(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychain reads run only on darwin")
	}

	live := keychainPayload(
		t,
		&Tokens{
			AccessToken:  "access-live",
			RefreshToken: "refresh-live",
			ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		},
	)
	loggedOut := keychainPayload(t, &Tokens{AccessToken: "", RefreshToken: "", ExpiresAt: 0})

	results := ReadCandidates(
		t.Context(),
		ReadOptions{
			KeychainService: DefaultKeychainService,
			Platform:        "darwin",
			Now:             time.Now(),
			KeychainRunner: scriptedKeychain(
				t,
				map[string]KeychainCommandResult{
					"test-user": {Stdout: live, Stderr: nil, ExitCode: 0, Err: nil},
					"":          {Stdout: loggedOut, Stderr: nil, ExitCode: 0, Err: nil},
				},
			),
			CurrentUsername: func() string { return "test-user" },
		},
	)

	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}

	if results[0].Label() != "keychain[test-user]" || !results[0].Metadata.AccessTokenPresent {
		t.Fatalf(
			"first result = %s access=%t",
			results[0].Label(),
			results[0].Metadata.AccessTokenPresent,
		)
	}

	if results[1].Label() != "keychain[default]" || results[1].Metadata.AccessTokenPresent {
		t.Fatalf(
			"second result = %s access=%t",
			results[1].Label(),
			results[1].Metadata.AccessTokenPresent,
		)
	}
}

func scriptedKeychain(
	t *testing.T,
	byAccount map[string]KeychainCommandResult,
) KeychainCommandRunner {
	t.Helper()

	return func(_ context.Context, args []string) KeychainCommandResult {
		account := ""

		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-a" {
				account = args[i+1]
			}
		}

		result, ok := byAccount[account]
		if !ok {
			return KeychainCommandResult{
				Stdout:   nil,
				Stderr:   []byte("item not found"),
				ExitCode: 44,
				Err:      errors.New("exit status 44"),
			}
		}

		return result
	}
}

func keychainPayload(t *testing.T, tokens *Tokens) []byte {
	t.Helper()

	encoded, err := json.Marshal(Document{ClaudeAIOauth: tokens})
	if err != nil {
		t.Fatalf("marshal keychain payload: %v", err)
	}

	return encoded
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

	encoded := keychainPayload(t, tokens)
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), encoded, 0o600); err != nil {
		t.Fatalf("write test credentials: %v", err)
	}
}
