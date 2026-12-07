package oauthcredentials

import (
	"context"
	"time"
)

// DefaultKeychainAccountLabel labels the keychain lookup without an account.
const DefaultKeychainAccountLabel = "default"

// KeychainCommandResult is one keychain query outcome.
type KeychainCommandResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	Err      error
}

// KeychainCommandRunner runs one keychain query.
type KeychainCommandRunner func(ctx context.Context, args []string) KeychainCommandResult

// keychainStore reads the macOS login keychain entry that Claude Code uses
// for its OAuth tokens. Every platform shares this struct, and the dispatcher
// in oauth_credentials.go builds it without a build tag. The darwin Read
// method lives in oauth_credentials_keychain_darwin.go and the non-darwin
// stub lives in oauth_credentials_keychain_other.go.
type keychainStore struct {
	keychainService string
	account         string
	now             time.Time
	run             KeychainCommandRunner
}

func (s keychainStore) Source() Source {
	return SourceKeychain
}

func (s keychainStore) accountLabel() string {
	if s.account == "" {
		return DefaultKeychainAccountLabel
	}

	return s.account
}

func (s keychainStore) queryArgs(service string) []string {
	args := []string{"find-generic-password", "-s", service}
	if s.account != "" {
		args = append(args, "-a", s.account)
	}

	return append(args, "-w")
}
