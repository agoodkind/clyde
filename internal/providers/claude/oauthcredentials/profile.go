package oauthcredentials

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"goodkind.io/clyde/internal/authprofile"
)

const (
	profileDirPerm  = 0o700
	profileFilePerm = 0o600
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

// ErrEmptyProfilePath reports an attempt to write a Claude profile credential
// file to an empty filesystem path.
var ErrEmptyProfilePath = errors.New("claude profile file path must not be empty")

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

	normalized, encoded, marshalErr := marshalProfileDocument(document)
	if marshalErr != nil {
		if !errors.Is(marshalErr, ErrMissingAccessToken) {
			slog.Warn(
				"providers.claude.oauth.profile_marshal_failed",
				"concern",
				"providers.claude.oauth",
				"profile",
				parsed.String(),
				"err",
				marshalErr,
			)
		}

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

	return writtenPath, normalized, nil
}

// WriteProfileDocument validates and atomically persists a typed Claude
// credential document for one named profile with 0600 permissions inside 0700
// directories.
//
// The default profile is rejected with ErrDefaultProfileImmutable so Clyde
// never modifies Claude Code's credential stores.
//
// Results:
//   - path: final path of the written profile JSON file.
//   - error: validation error, ErrDefaultProfileImmutable,
//     ErrMissingAccessToken, or write failure.
func WriteProfileDocument(
	stateDir string,
	profile authprofile.ProfileID,
	doc *Document,
) (string, error) {
	store, parsed, err := openNamedProfileStore(stateDir, profile)
	if err != nil {
		return "", err
	}

	_, encoded, marshalErr := marshalProfileDocument(doc)
	if marshalErr != nil {
		if errors.Is(marshalErr, ErrMissingAccessToken) {
			return "", ErrMissingAccessToken
		}

		slog.Warn(
			"providers.claude.oauth.profile_marshal_failed",
			"concern",
			"providers.claude.oauth",
			"profile",
			parsed.String(),
			"err",
			marshalErr,
		)

		return "", fmt.Errorf("marshal Claude profile %s: %w", parsed, marshalErr)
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

		return "", fmt.Errorf("write Claude profile %s: %w", parsed, writeErr)
	}

	return writtenPath, nil
}

// WriteProfileFile validates and atomically writes a typed Claude credential
// document to an explicit named-profile file path with 0600 permissions inside
// a 0700 parent directory.
//
// Callers must only pass paths for Clyde-owned named profiles. Existing files
// are replaced via a synced temporary file in the same directory and atomic
// rename.
//
// Results:
//   - error: ErrEmptyProfilePath, ErrMissingAccessToken, or filesystem error.
func WriteProfileFile(path string, doc *Document) error {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return ErrEmptyProfilePath
	}

	_, encoded, marshalErr := marshalProfileDocument(doc)
	if marshalErr != nil {
		if errors.Is(marshalErr, ErrMissingAccessToken) {
			return ErrMissingAccessToken
		}

		slog.Warn(
			"providers.claude.oauth.profile_marshal_failed",
			"concern",
			"providers.claude.oauth",
			"path",
			trimmedPath,
			"err",
			marshalErr,
		)

		return fmt.Errorf("marshal Claude profile file %s: %w", trimmedPath, marshalErr)
	}

	cleanPath := filepath.Clean(trimmedPath)
	parentDir := filepath.Dir(cleanPath)

	if err := os.MkdirAll(parentDir, profileDirPerm); err != nil {
		slog.Warn(
			"providers.claude.oauth.profile_mkdir_failed",
			"concern",
			"providers.claude.oauth",
			"path",
			parentDir,
			"err",
			err,
		)

		return fmt.Errorf("create Claude profile directory %s: %w", parentDir, err)
	}

	tempFile, err := os.CreateTemp(parentDir, ".profile-*.tmp")
	if err != nil {
		slog.Warn(
			"providers.claude.oauth.profile_temp_create_failed",
			"concern",
			"providers.claude.oauth",
			"path",
			parentDir,
			"err",
			err,
		)

		return fmt.Errorf("create temp Claude profile file in %s: %w", parentDir, err)
	}

	tempPath := tempFile.Name()
	cleanupTemp := func() {
		_ = os.Remove(tempPath)
	}

	if err := writeProfileTempFile(tempFile, encoded); err != nil {
		cleanupTemp()
		slog.Warn(
			"providers.claude.oauth.profile_temp_write_failed",
			"concern",
			"providers.claude.oauth",
			"path",
			cleanPath,
			"err",
			err,
		)

		return fmt.Errorf("write temp Claude profile file %s: %w", cleanPath, err)
	}

	if err := os.Rename(tempPath, cleanPath); err != nil {
		cleanupTemp()
		slog.Warn(
			"providers.claude.oauth.profile_rename_failed",
			"concern",
			"providers.claude.oauth",
			"path",
			cleanPath,
			"err",
			err,
		)

		return fmt.Errorf("replace Claude profile file %s: %w", cleanPath, err)
	}

	return nil
}

func marshalProfileDocument(doc *Document) (*Document, []byte, error) {
	if doc == nil || doc.ClaudeAIOauth == nil ||
		strings.TrimSpace(doc.ClaudeAIOauth.AccessToken) == "" {
		return nil, nil, ErrMissingAccessToken
	}

	normalized := &Document{
		ClaudeAIOauth: doc.ClaudeAIOauth.Clone(),
		AccountUUID:   strings.TrimSpace(doc.AccountUUID),
	}

	encoded, err := json.MarshalIndent(normalized, "", "  ")
	if err != nil {
		slog.Warn(
			"providers.claude.oauth.marshal_document_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			err,
		)

		return nil, nil, fmt.Errorf("marshal credentials document: %w", err)
	}

	return normalized, encoded, nil
}

func writeProfileTempFile(file *os.File, payload []byte) error {
	if err := file.Chmod(profileFilePerm); err != nil {
		_ = file.Close()
		slog.Warn(
			"providers.claude.oauth.profile_temp_chmod_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			err,
		)

		return fmt.Errorf("chmod temp Claude profile: %w", err)
	}

	if _, err := file.Write(payload); err != nil {
		_ = file.Close()
		slog.Warn(
			"providers.claude.oauth.profile_temp_write_bytes_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			err,
		)

		return fmt.Errorf("write temp Claude profile bytes: %w", err)
	}

	if err := file.Sync(); err != nil {
		_ = file.Close()
		slog.Warn(
			"providers.claude.oauth.profile_temp_sync_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			err,
		)

		return fmt.Errorf("sync temp Claude profile: %w", err)
	}

	if err := file.Close(); err != nil {
		slog.Warn(
			"providers.claude.oauth.profile_temp_close_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			err,
		)

		return fmt.Errorf("close temp Claude profile: %w", err)
	}

	return nil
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
