package oauthcredentials

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/authprofile"
)

// ProviderKey identifies Anthropic Claude inside Clyde's shared login profile
// store.
const ProviderKey authprofile.ProviderKey = "anthropic"

// ErrDefaultProfileImmutable reports an attempt to overwrite or delete the
// provider-owned default Claude login through Clyde's named profile helpers.
var ErrDefaultProfileImmutable = errors.New(
	"claude default profile is provider-owned; pass a named --profile",
)

// ErrMissingAccessToken reports a Claude credential payload without an access
// token.
var ErrMissingAccessToken = errors.New(
	"claude credentials JSON must contain claudeAiOauth.accessToken",
)

func openNamedProfileStore(
	stateDir string,
	profile authprofile.ProfileID,
) (authprofile.Store, authprofile.ProfileID, error) {
	parsed, err := authprofile.ParseProfileID(profile.String())
	if err != nil {
		slog.Warn(
			"providers.claude.oauth.profile_invalid",
			"concern",
			"providers.claude.oauth",
			"profile",
			profile.String(),
			"err",
			err,
		)

		return authprofile.Store{}, "", fmt.Errorf("validate Claude profile ID: %w", err)
	}

	if parsed == authprofile.DefaultProfile {
		return authprofile.Store{}, "", ErrDefaultProfileImmutable
	}

	store, err := authprofile.NewStore(stateDir, ProviderKey)
	if err != nil {
		slog.Warn(
			"providers.claude.oauth.store_open_failed",
			"concern",
			"providers.claude.oauth",
			"profile",
			parsed.String(),
			"err",
			err,
		)

		return authprofile.Store{}, "", fmt.Errorf("open Claude profile store: %w", err)
	}

	return store, parsed, nil
}

// ProfilePath resolves the credential JSON path for one named Claude login
// profile under <stateDir>/auth/anthropic/profiles/<profile>.json.
//
// The default profile is rejected because it reads Claude Code's own
// credential stores rather than Clyde's managed profile directory.
//
// Results:
//   - path: resolved file path for the named Claude profile.
//   - error: validation error, ErrDefaultProfileImmutable, or empty state dir.
func ProfilePath(stateDir string, profile authprofile.ProfileID) (string, error) {
	store, parsed, err := openNamedProfileStore(stateDir, profile)
	if err != nil {
		return "", err
	}

	targetPath, err := store.Path(parsed)
	if err != nil {
		slog.Warn(
			"providers.claude.oauth.profile_path_failed",
			"concern",
			"providers.claude.oauth",
			"profile",
			parsed.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("resolve Claude profile path: %w", err)
	}

	return targetPath, nil
}

// ReadProfile loads the stored credential document for one named Claude login
// profile without falling back to macOS Keychain or ~/.claude.
//
// A missing profile file returns found=false and a nil error.
//
// Results:
//   - document: parsed Claude credential document when found.
//   - found: true when the profile file exists on disk.
//   - error: validation error, filesystem read error, or JSON decode error.
func ReadProfile(
	stateDir string,
	profile authprofile.ProfileID,
) (*Document, bool, error) {
	store, parsed, err := openNamedProfileStore(stateDir, profile)
	if err != nil {
		return nil, false, err
	}

	data, found, err := store.Read(parsed)
	if err != nil {
		slog.Warn(
			"providers.claude.oauth.profile_read_failed",
			"concern",
			"providers.claude.oauth",
			"profile",
			parsed.String(),
			"err",
			err,
		)

		return nil, false, fmt.Errorf("read Claude profile %s: %w", parsed, err)
	}

	if !found {
		return nil, false, nil
	}

	var rawDoc credentialsDocument
	if parseErr := json.Unmarshal(data, &rawDoc); parseErr != nil {
		slog.Warn(
			"providers.claude.oauth.parse_blob_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			parseErr,
		)

		return nil, true, fmt.Errorf("unmarshal credentials: %w", parseErr)
	}

	return &Document{
		ClaudeAIOauth: rawDoc.ClaudeAIOauth.Clone(),
		AccountUUID:   strings.TrimSpace(rawDoc.AccountUUID),
	}, true, nil
}

// WriteProfile validates and atomically persists a named Claude credential
// payload with 0600 permissions inside 0700 directories.
//
// Only payloads matching Claude's standard {"claudeAiOauth": {...}} shape
// with a non-empty accessToken are accepted. Any accountUuid already present in
// payload is preserved. The default profile is rejected so Clyde never mutates
// Claude Code's credential stores.
//
// Results:
//   - path: final path of the written profile JSON file.
//   - document: parsed credential document written to disk.
//   - error: validation error, ErrDefaultProfileImmutable, or write failure.
func WriteProfile(
	stateDir string,
	profile authprofile.ProfileID,
	payload []byte,
) (string, *Document, error) {
	return WriteProfileWithAccountUUID(stateDir, profile, payload, "")
}

// WriteProfileWithAccountUUID validates and atomically persists a named Claude
// credential payload with an optional explicit accountUuid override.
//
// When accountUUID is non-empty after trimming, it overrides any accountUuid in
// payload; when empty, any accountUuid already present in payload is preserved.
//
// Results:
//   - path: final path of the written profile JSON file.
//   - document: parsed credential document written to disk.
//   - error: validation error, ErrDefaultProfileImmutable, or write failure.
func WriteProfileWithAccountUUID(
	stateDir string,
	profile authprofile.ProfileID,
	payload []byte,
	accountUUID string,
) (string, *Document, error) {
	store, parsed, err := openNamedProfileStore(stateDir, profile)
	if err != nil {
		return "", nil, err
	}

	var rawDoc credentialsDocument
	if parseErr := json.Unmarshal(payload, &rawDoc); parseErr != nil {
		slog.Warn(
			"providers.claude.oauth.parse_blob_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			parseErr,
		)

		return "", nil, fmt.Errorf("unmarshal credentials: %w", parseErr)
	}

	tokens := rawDoc.ClaudeAIOauth.Clone()
	if tokens == nil || strings.TrimSpace(tokens.AccessToken) == "" {
		return "", nil, ErrMissingAccessToken
	}

	resolvedAccountUUID := strings.TrimSpace(accountUUID)
	if resolvedAccountUUID == "" {
		resolvedAccountUUID = strings.TrimSpace(rawDoc.AccountUUID)
	}

	document := &Document{
		ClaudeAIOauth: tokens,
		AccountUUID:   resolvedAccountUUID,
	}
	encoded, marshalErr := json.MarshalIndent(document, "", "  ")
	if marshalErr != nil {
		slog.Warn(
			"providers.claude.oauth.profile_marshal_failed",
			"concern",
			"providers.claude.oauth",
			"profile",
			parsed.String(),
			"err",
			marshalErr,
		)

		return "", nil, fmt.Errorf("marshal Claude profile %s: %w", parsed, marshalErr)
	}

	writtenPath, writeErr := store.Write(parsed, encoded)
	if writeErr != nil {
		slog.Warn(
			"providers.claude.oauth.profile_write_failed",
			"concern",
			"providers.claude.oauth",
			"profile",
			parsed.String(),
			"err",
			writeErr,
		)

		return "", nil, fmt.Errorf("write Claude profile %s: %w", parsed, writeErr)
	}

	return writtenPath, document, nil
}

// DeleteProfile removes one named Claude profile file from Clyde's store.
//
// Removing an absent profile returns removed=false with a nil error. The
// default profile is rejected so Claude Code's credential stores remain
// untouched.
//
// Results:
//   - removed: true when an existing profile file was removed.
//   - error: validation error, ErrDefaultProfileImmutable, or removal failure.
func DeleteProfile(stateDir string, profile authprofile.ProfileID) (bool, error) {
	store, parsed, err := openNamedProfileStore(stateDir, profile)
	if err != nil {
		return false, err
	}

	removed, err := store.Delete(parsed)
	if err != nil {
		slog.Warn(
			"providers.claude.oauth.profile_delete_failed",
			"concern",
			"providers.claude.oauth",
			"profile",
			parsed.String(),
			"err",
			err,
		)

		return false, fmt.Errorf("delete Claude profile %s: %w", parsed, err)
	}

	return removed, nil
}

// ListProfiles returns all named Claude profile identifiers stored under
// <stateDir>/auth/anthropic/profiles/.
//
// Entries named "default" are excluded because default auth is provider-owned.
//
// Results:
//   - profiles: sorted list of stored named ProfileIDs.
//   - error: store initialization or directory read error.
func ListProfiles(stateDir string) ([]authprofile.ProfileID, error) {
	store, err := authprofile.NewStore(stateDir, ProviderKey)
	if err != nil {
		slog.Warn(
			"providers.claude.oauth.store_open_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			err,
		)

		return nil, fmt.Errorf("open Claude profile store: %w", err)
	}

	listed, err := store.List()
	if err != nil {
		slog.Warn(
			"providers.claude.oauth.profile_list_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			err,
		)

		return nil, fmt.Errorf("list Claude profiles: %w", err)
	}

	profiles := make([]authprofile.ProfileID, 0, len(listed))
	for _, profile := range listed {
		if profile == authprofile.DefaultProfile {
			continue
		}

		profiles = append(profiles, profile)
	}

	return profiles, nil
}
