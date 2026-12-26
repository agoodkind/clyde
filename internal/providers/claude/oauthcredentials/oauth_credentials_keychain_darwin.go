//go:build darwin

package oauthcredentials

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
)

// securityBinaryPath is the absolute path to the macOS keychain tool. Clyde
// reads keychain items through this binary because every keychain entry's ACL
// grants /usr/bin/security by default. An in-process Security framework call
// presents the clyde binary as the requesting identity and produces an
// operator authorization prompt on macOS in practice.
const securityBinaryPath = "/usr/bin/security"

// itemNotFoundExitCode is the exit status `security find-generic-password`
// returns when no entry matches the search. Mapped to a "no credential"
// result so callers distinguish absence from a read failure.
const itemNotFoundExitCode = 44

func runSecurityCommand(ctx context.Context, args []string) KeychainCommandResult {
	cmd := exec.CommandContext(ctx, securityBinaryPath)
	cmd.Args = append([]string{securityBinaryPath}, args...)
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()

	exitCode := 0
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		exitCode = exitErr.ExitCode()
	}

	slog.DebugContext(
		ctx,
		"oauthcredentials.keychain.command_finished",
		"concern",
		"providers.claude.oauth",
		"component",
		"oauthcredentials",
		"exit_code",
		exitCode,
	)

	return KeychainCommandResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		ExitCode: exitCode,
		Err:      err,
	}
}

// Read fetches the generic-password entry that matches s.keychainService. A
// missing entry yields a result with Present=false and no error. Callers use
// that result to tell "not configured" apart from a genuine read failure.
func (s keychainStore) Read(ctx context.Context) ReadResult {
	keychainService, err := cleanKeychainService(s.keychainService)
	if err != nil {
		return ReadResult{
			Source:          SourceKeychain,
			KeychainAccount: s.accountLabel(),
			Tokens:          nil,
			Present:         false,
			Err:             err,
			Metadata:        emptyMetadata(),
		}
	}

	run := s.run
	if run == nil {
		run = runSecurityCommand
	}

	result := run(ctx, s.queryArgs(keychainService))
	if result.Err != nil {
		return s.failedResult(ctx, result)
	}

	data := bytes.TrimSpace(result.Stdout)
	if len(data) == 0 {
		slog.DebugContext(
			ctx,
			"oauthcredentials.keychain.read_empty",
			"concern",
			"providers.claude.oauth",
			"component",
			"oauthcredentials",
			"service",
			s.keychainService,
			"keychain_account",
			s.accountLabel(),
		)

		return s.emptyResult()
	}

	tokens, metadata, parseErr := parseBlob(data, s.now, 0)
	slog.DebugContext(
		ctx,
		"oauthcredentials.keychain.read_ok",
		"concern",
		"providers.claude.oauth",
		"component",
		"oauthcredentials",
		"service",
		s.keychainService,
		"keychain_account",
		s.accountLabel(),
		"present",
		tokens != nil,
		"access_token_present",
		metadata.AccessTokenPresent,
	)

	return ReadResult{
		Source:          SourceKeychain,
		KeychainAccount: s.accountLabel(),
		Tokens:          tokens,
		Present:         tokens != nil,
		Err:             parseErr,
		Metadata:        metadata,
	}
}

func (s keychainStore) failedResult(ctx context.Context, result KeychainCommandResult) ReadResult {
	if result.ExitCode == itemNotFoundExitCode {
		slog.DebugContext(
			ctx,
			"oauthcredentials.keychain.read_missing",
			"concern",
			"providers.claude.oauth",
			"component",
			"oauthcredentials",
			"service",
			s.keychainService,
			"keychain_account",
			s.accountLabel(),
		)

		return s.emptyResult()
	}

	stderr := bytes.TrimSpace(result.Stderr)
	slog.WarnContext(
		ctx,
		"oauthcredentials.keychain.read_failed",
		"concern",
		"providers.claude.oauth",
		"component",
		"oauthcredentials",
		"service",
		s.keychainService,
		"keychain_account",
		s.accountLabel(),
		"exit_code",
		result.ExitCode,
		"err",
		result.Err.Error(),
		"stderr",
		stderr,
	)

	return ReadResult{
		Source:          SourceKeychain,
		KeychainAccount: s.accountLabel(),
		Tokens:          nil,
		Present:         false,
		Err: fmt.Errorf(
			"keychain query %q account %q: %w (stderr=%s)",
			s.keychainService,
			s.accountLabel(),
			result.Err,
			stderr,
		),
		Metadata: emptyMetadata(),
	}
}

func cleanKeychainService(service string) (string, error) {
	service = strings.TrimSpace(service)
	if service == "" {
		return "", fmt.Errorf("empty keychain service")
	}

	if strings.ContainsRune(service, 0) {
		return "", fmt.Errorf("keychain service contains NUL")
	}

	return service, nil
}

func (s keychainStore) queryArgs(service string) []string {
	args := []string{"find-generic-password", "-s", service}
	if s.account != "" {
		args = append(args, "-a", s.account)
	}

	return append(args, "-w")
}

func (s keychainStore) emptyResult() ReadResult {
	return ReadResult{
		Source:          SourceKeychain,
		KeychainAccount: s.accountLabel(),
		Tokens:          nil,
		Present:         false,
		Err:             nil,
		Metadata:        emptyMetadata(),
	}
}

// emptyMetadata returns the zero Metadata with every field set explicitly.
// The package's struct-literal rule (exhaustruct) requires fully populated
// literals; centralizing the zero shape avoids repeating the field list at
// every keychain return site.
func emptyMetadata() Metadata {
	return Metadata{
		AccessTokenPresent:  false,
		RefreshTokenPresent: false,
		ExpiresAtPresent:    false,
		ExpiresAt:           0,
		Expired:             false,
		HasInferenceScope:   false,
		Scopes:              nil,
		Fingerprint:         "",
		FileMtime:           0,
	}
}
