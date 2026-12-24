package authprofile

import (
	"errors"
	"strings"
)

const (
	// DefaultProfile is the login profile used on unrestricted adapter
	// ports and when a CLI command omits the profile flag.
	DefaultProfile ProfileID = "default"

	maxSlugLength = 64
)

var (
	// ErrEmptyStateDir reports a missing Clyde state directory path.
	ErrEmptyStateDir = errors.New("authprofile: state directory is required")
	// ErrInvalidProviderKey reports a malformed provider slug.
	ErrInvalidProviderKey = errors.New(
		"authprofile: provider key must be 1 to 64 lowercase ASCII letters, digits, hyphens, or underscores",
	)
	// ErrInvalidProfileID reports a malformed login profile slug.
	ErrInvalidProfileID = errors.New(
		"authprofile: profile ID must be 1 to 64 lowercase ASCII letters, digits, hyphens, or underscores",
	)
	// ErrEmptyPayload reports an attempt to persist an empty credential payload.
	ErrEmptyPayload = errors.New("authprofile: credential payload is required")
	// ErrInvalidPort reports a TCP port outside the 1..65535 range.
	ErrInvalidPort = errors.New("authprofile: listener port must be between 1 and 65535")
	// ErrProviderNotExposed reports a provider omitted on a custom adapter port.
	ErrProviderNotExposed = errors.New("authprofile: provider is not exposed on this port")
	// ErrProviderLoaderMissing reports an unregistered provider auth loader.
	ErrProviderLoaderMissing = errors.New("authprofile: provider auth loader is not registered")
	// ErrAccountIDUnavailable reports a token source without account lookup.
	ErrAccountIDUnavailable = errors.New(
		"authprofile: token source does not provide account identity",
	)
	// ErrEmptyProfileList reports an empty profile list bound to a port.
	ErrEmptyProfileList = errors.New("authprofile: port login profile list must be non-empty")
	// ErrDuplicateProfile reports a repeated profile ID in one port binding.
	ErrDuplicateProfile = errors.New(
		"authprofile: port login profile list contains duplicate profile",
	)
)

// ProviderKey identifies one credential provider namespace on disk and in
// per-port login maps, such as "antigravity", "anthropic", or "codex".
type ProviderKey string

// ParseProviderKey validates a raw provider key slug.
//
// Leading and trailing whitespace is rejected so configuration errors fail
// loudly instead of silently matching another key.
//
// Results:
//   - key: validated provider key slug.
//   - error: ErrInvalidProviderKey when the slug is empty or invalid.
func ParseProviderKey(raw string) (ProviderKey, error) {
	if !isValidSlug(raw) {
		return "", ErrInvalidProviderKey
	}

	return ProviderKey(raw), nil
}

// String returns the provider key string.
//
// Callers use this form for file paths, logs, and config keys.
//
// Results:
//   - value: underlying provider key string.
func (key ProviderKey) String() string {
	return string(key)
}

// Valid reports whether the provider key satisfies the slug rules.
//
// Valid keys contain only lowercase ASCII letters, digits, hyphens, and
// underscores and start with a letter or digit.
//
// Results:
//   - valid: true when key is a valid provider slug.
func (key ProviderKey) Valid() bool {
	return isValidSlug(string(key))
}

// ProfileID identifies one named login stored for a provider.
type ProfileID string

// ParseProfileID validates a raw login profile identifier.
//
// Valid profile IDs are safe single path segments and never allow path
// separators, dots, uppercase characters, or whitespace.
//
// Results:
//   - profile: validated login profile identifier.
//   - error: ErrInvalidProfileID when the identifier is empty or invalid.
func ParseProfileID(raw string) (ProfileID, error) {
	if !isValidSlug(raw) {
		return "", ErrInvalidProfileID
	}

	return ProfileID(raw), nil
}

// ResolveCLIProfileID parses an optional CLI profile flag value.
//
// An empty or whitespace-only flag resolves to DefaultProfile so existing
// commands continue targeting the primary login without extra flags.
//
// Results:
//   - profile: DefaultProfile when raw is blank, or the validated slug.
//   - error: ErrInvalidProfileID when a non-blank value is invalid.
func ResolveCLIProfileID(raw string) (ProfileID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultProfile, nil
	}

	return ParseProfileID(trimmed)
}

// String returns the profile identifier string.
//
// Callers use this form for file names, status tables, and logs.
//
// Results:
//   - value: underlying profile identifier string.
func (profile ProfileID) String() string {
	return string(profile)
}

// Valid reports whether the profile identifier satisfies the slug rules.
//
// Valid profile IDs contain only lowercase ASCII letters, digits, hyphens,
// and underscores and start with a letter or digit.
//
// Results:
//   - valid: true when profile is a valid profile slug.
func (profile ProfileID) Valid() bool {
	return isValidSlug(string(profile))
}

func isValidSlug(value string) bool {
	if len(value) == 0 || len(value) > maxSlugLength {
		return false
	}

	for index := range len(value) {
		char := value[index]
		isLower := char >= 'a' && char <= 'z'
		isDigit := char >= '0' && char <= '9'
		if index == 0 {
			if !isLower && !isDigit {
				return false
			}

			continue
		}

		if !isLower && !isDigit && char != '-' && char != '_' {
			return false
		}
	}

	return true
}
