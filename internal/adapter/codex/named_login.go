package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"goodkind.io/clyde/internal/authprofile"
)

// ProfileProviderKey identifies Codex in Clyde's shared login profile store.
const ProfileProviderKey authprofile.ProviderKey = "codex"

// ErrDefaultProfileImmutable reports an attempt to overwrite or delete the
// provider-owned default Codex auth file through Clyde's named profile helpers.
var ErrDefaultProfileImmutable = errors.New(
	"codex default profile is provider-owned; pass a named --profile",
)

// ErrMissingCodexAccessToken reports a Codex auth JSON payload without
// tokens.access_token.
var ErrMissingCodexAccessToken = errors.New("codex auth JSON must contain tokens.access_token")

// ProfileMetadata summarizes non-secret fields from a Codex auth.json file.
type ProfileMetadata struct {
	HasAccessToken  bool
	HasRefreshToken bool
	AccountID       string
	AuthMode        string
	LastRefresh     string
	ExpiresAt       time.Time
}

func openNamedCodexProfileStore(
	stateDir string,
	profile authprofile.ProfileID,
) (authprofile.Store, authprofile.ProfileID, error) {
	parsed, err := authprofile.ParseProfileID(profile.String())
	if err != nil {
		slog.Warn(
			"adapter.codex.profile.invalid_id",
			"concern",
			"adapter.providers.codex.request",
			"profile",
			profile.String(),
			"err",
			err,
		)

		return authprofile.Store{}, "", fmt.Errorf("validate Codex profile ID: %w", err)
	}

	if parsed == authprofile.DefaultProfile {
		return authprofile.Store{}, "", ErrDefaultProfileImmutable
	}

	store, err := authprofile.NewStore(stateDir, ProfileProviderKey)
	if err != nil {
		slog.Warn(
			"adapter.codex.profile.store_open_failed",
			"concern",
			"adapter.providers.codex.request",
			"profile",
			parsed.String(),
			"err",
			err,
		)

		return authprofile.Store{}, "", fmt.Errorf("open Codex profile store: %w", err)
	}

	return store, parsed, nil
}

// ResolveDefaultAuthFilePath resolves the configured default Codex auth file
// path, expanding a leading tilde or falling back to ~/.codex/auth.json.
//
// Results:
//   - path: resolved path for the default Codex auth.json file.
func ResolveDefaultAuthFilePath(configured string) string {
	return resolveCodexAuthFilePath(configured)
}

// ProfileAuthFilePath resolves the credential file path for one named Codex
// login profile under <stateDir>/auth/codex/profiles/<profile>.json.
//
// The default profile is rejected because it reads the operator's configured
// default Codex auth file rather than Clyde's managed profile store.
//
// Results:
//   - path: resolved file path for the named Codex profile.
//   - error: validation error, ErrDefaultProfileImmutable, or empty state dir.
func ProfileAuthFilePath(stateDir string, profile authprofile.ProfileID) (string, error) {
	store, parsed, err := openNamedCodexProfileStore(stateDir, profile)
	if err != nil {
		return "", err
	}

	targetPath, err := store.Path(parsed)
	if err != nil {
		slog.Warn(
			"adapter.codex.profile.path_failed",
			"concern",
			"adapter.providers.codex.request",
			"profile",
			parsed.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("resolve Codex profile path: %w", err)
	}

	return targetPath, nil
}

// NewProfileAuthManager constructs a Codex AuthManager bound to one login
// profile. The default profile uses defaultAuthFile (or ~/.codex/auth.json).
// Named profiles read and refresh only
// <stateDir>/auth/codex/profiles/<profile>.json without falling back to the
// default auth file.
//
// Results:
//   - manager: AuthManager bound to the validated profile.
//   - error: validation error, empty state directory, or path error.
func NewProfileAuthManager(
	defaultAuthFile string,
	stateDir string,
	profile authprofile.ProfileID,
	opts AuthManagerOptions,
) (*AuthManager, error) {
	parsed, err := authprofile.ParseProfileID(profile.String())
	if err != nil {
		slog.Warn(
			"adapter.codex.profile.invalid_id",
			"concern",
			"adapter.providers.codex.request",
			"profile",
			profile.String(),
			"err",
			err,
		)

		return nil, fmt.Errorf("validate Codex profile ID: %w", err)
	}

	if parsed == authprofile.DefaultProfile {
		return NewAuthManager(defaultAuthFile, opts), nil
	}

	targetPath, err := ProfileAuthFilePath(stateDir, parsed)
	if err != nil {
		return nil, err
	}

	return NewAuthManager(targetPath, opts), nil
}

// InspectAuthFile parses non-secret metadata from a Codex auth JSON file.
//
// A missing file returns found=false and a nil error.
//
// Results:
//   - metadata: non-secret token and account metadata.
//   - found: true when the file exists on disk.
//   - error: filesystem read error or JSON decode error.
func InspectAuthFile(path string) (ProfileMetadata, bool, error) {
	// #nosec G304 -- path is resolved from configured auth_file or validated profile store path.
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return emptyProfileMetadata(), false, nil
	}

	if err != nil {
		slog.Warn(
			"adapter.codex.profile.inspect_read_failed",
			"concern",
			"adapter.providers.codex.request",
			"path",
			path,
			"err",
			err,
		)

		return emptyProfileMetadata(), false, fmt.Errorf("read codex auth file: %w", err)
	}

	metadata, parseErr := parseProfileMetadata(data)
	if parseErr != nil {
		return emptyProfileMetadata(), true, parseErr
	}

	return metadata, true, nil
}

// WriteProfile validates and atomically persists a named Codex auth.json
// payload with 0600 permissions inside 0700 directories.
//
// Unknown top-level and token fields are preserved intact. The default profile
// is rejected so Clyde never mutates ~/.codex/auth.json through import.
//
// Results:
//   - path: final path of the written profile JSON file.
//   - metadata: non-secret metadata parsed from the imported payload.
//   - error: validation error, ErrDefaultProfileImmutable, or write failure.
func WriteProfile(
	stateDir string,
	profile authprofile.ProfileID,
	payload []byte,
) (string, ProfileMetadata, error) {
	store, parsed, err := openNamedCodexProfileStore(stateDir, profile)
	if err != nil {
		return "", emptyProfileMetadata(), err
	}

	metadata, parseErr := parseProfileMetadata(payload)
	if parseErr != nil {
		return "", emptyProfileMetadata(), parseErr
	}

	if !metadata.HasAccessToken {
		return "", emptyProfileMetadata(), ErrMissingCodexAccessToken
	}

	writtenPath, writeErr := store.Write(parsed, payload)
	if writeErr != nil {
		slog.Warn(
			"adapter.codex.profile.write_failed",
			"concern",
			"adapter.providers.codex.request",
			"profile",
			parsed.String(),
			"err",
			writeErr,
		)

		return "", emptyProfileMetadata(), fmt.Errorf(
			"write Codex profile %s: %w",
			parsed,
			writeErr,
		)
	}

	return writtenPath, metadata, nil
}

// DeleteProfile removes one named Codex profile file from Clyde's store.
//
// Removing an absent profile returns removed=false with a nil error. The
// default profile is rejected so ~/.codex/auth.json remains untouched.
//
// Results:
//   - removed: true when an existing profile file was removed.
//   - error: validation error, ErrDefaultProfileImmutable, or removal failure.
func DeleteProfile(stateDir string, profile authprofile.ProfileID) (bool, error) {
	store, parsed, err := openNamedCodexProfileStore(stateDir, profile)
	if err != nil {
		return false, err
	}

	removed, err := store.Delete(parsed)
	if err != nil {
		slog.Warn(
			"adapter.codex.profile.delete_failed",
			"concern",
			"adapter.providers.codex.request",
			"profile",
			parsed.String(),
			"err",
			err,
		)

		return false, fmt.Errorf("delete Codex profile %s: %w", parsed, err)
	}

	return removed, nil
}

// ListProfiles returns all named Codex profile identifiers stored under
// <stateDir>/auth/codex/profiles/.
//
// Entries named "default" are excluded because default auth is provider-owned.
//
// Results:
//   - profiles: sorted list of stored named ProfileIDs.
//   - error: store initialization or directory read error.
func ListProfiles(stateDir string) ([]authprofile.ProfileID, error) {
	store, err := authprofile.NewStore(stateDir, ProfileProviderKey)
	if err != nil {
		slog.Warn(
			"adapter.codex.profile.store_open_failed",
			"concern",
			"adapter.providers.codex.request",
			"err",
			err,
		)

		return nil, fmt.Errorf("open Codex profile store: %w", err)
	}

	listed, err := store.List()
	if err != nil {
		slog.Warn(
			"adapter.codex.profile.list_failed",
			"concern",
			"adapter.providers.codex.request",
			"err",
			err,
		)

		return nil, fmt.Errorf("list Codex profiles: %w", err)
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

func parseProfileMetadata(data []byte) (ProfileMetadata, error) {
	var doc codexAuthFile
	if err := json.Unmarshal(data, &doc); err != nil {
		slog.Warn(
			"adapter.codex.profile.metadata_unmarshal_failed",
			"concern",
			"adapter.providers.codex.request",
			"err",
			err,
		)

		return emptyProfileMetadata(), fmt.Errorf("unmarshal codex auth file: %w", err)
	}

	metadata := ProfileMetadata{
		HasAccessToken:  strings.TrimSpace(doc.tokens.accessToken) != "",
		HasRefreshToken: strings.TrimSpace(doc.tokens.refreshToken) != "",
		AccountID:       strings.TrimSpace(doc.tokens.accountID),
		AuthMode:        stringFromRaw(doc.rawTop, "auth_mode"),
		LastRefresh:     strings.TrimSpace(doc.lastRefresh),
		ExpiresAt:       time.Time{},
	}

	if metadata.HasAccessToken {
		if expiry, err := parseCodexAccessTokenExpiry(doc.tokens.accessToken); err == nil {
			metadata.ExpiresAt = expiry.UTC()
		}
	}

	return metadata, nil
}

func emptyProfileMetadata() ProfileMetadata {
	return ProfileMetadata{
		HasAccessToken:  false,
		HasRefreshToken: false,
		AccountID:       "",
		AuthMode:        "",
		LastRefresh:     "",
		ExpiresAt:       time.Time{},
	}
}
