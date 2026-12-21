package oauthcredentials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"goodkind.io/clyde/internal/authprofile"
)

const (
	// ProviderKey identifies Antigravity inside Clyde's shared login profile
	// store.
	ProviderKey authprofile.ProviderKey = "antigravity"
	// ManagedDirName is the subdirectory under Clyde's state dir for tokens.
	ManagedDirName = "antigravity"
	// ManagedTokenFileName is the filename of Clyde's managed OAuth token.
	// #nosec G101 -- this is a local filename, not a credential value.
	ManagedTokenFileName = "oauth-token.json"
	// ManagedSourceLabel identifies credentials loaded from Clyde's state file.
	ManagedSourceLabel = "clyde"
)

var errEmptyStateDir = errors.New("state directory is required for Antigravity token storage")

// ManagedStore reads Clyde's managed Antigravity OAuth token file.
type ManagedStore struct {
	path                 string
	profile              authprofile.ProfileID
	expectedClientDigest string
}

func resolveProfile(profile authprofile.ProfileID) (authprofile.ProfileID, error) {
	if profile == "" {
		return authprofile.DefaultProfile, nil
	}

	parsed, err := authprofile.ParseProfileID(profile.String())
	if err != nil {
		slog.Warn(
			"antigravity.credential_source.invalid_profile",
			"concern",
			"adapter.providers.antigravity.oauth",
			"err",
			err,
		)

		return "", fmt.Errorf("validate Antigravity profile ID: %w", err)
	}

	return parsed, nil
}

// ManagedTokenPath returns the Clyde-managed Antigravity token file path.
//
// An empty state directory disables managed token lookup and returns empty.
//
// Results:
//   - file path: cleaned <stateDir>/antigravity/oauth-token.json path.
func ManagedTokenPath(stateDir string) string {
	trimmed := strings.TrimSpace(stateDir)
	if trimmed == "" {
		return ""
	}

	return filepath.Join(filepath.Clean(trimmed), ManagedDirName, ManagedTokenFileName)
}

// ManagedProfileTokenPath resolves the managed token file path for one
// Antigravity login profile.
//
// The default profile uses <stateDir>/antigravity/oauth-token.json for
// backward compatibility. Named profiles use the shared authprofile store path
// <stateDir>/auth/antigravity/profiles/<profile>.json.
//
// Results:
//   - file path: resolved credential file path for the validated profile.
//   - error: empty state directory or invalid profile identifier.
func ManagedProfileTokenPath(stateDir string, profile authprofile.ProfileID) (string, error) {
	if strings.TrimSpace(stateDir) == "" {
		return "", errEmptyStateDir
	}

	parsed, err := resolveProfile(profile)
	if err != nil {
		return "", err
	}

	if parsed == authprofile.DefaultProfile {
		return ManagedTokenPath(stateDir), nil
	}

	store, err := authprofile.NewStore(stateDir, ProviderKey)
	if err != nil {
		slog.Warn(
			"antigravity.credential_source.open_store_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"err",
			err,
		)

		return "", fmt.Errorf("open Antigravity profile store: %w", err)
	}

	resolvedPath, err := store.Path(parsed)
	if err != nil {
		slog.Warn(
			"antigravity.credential_source.resolve_path_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"profile",
			parsed.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("resolve Antigravity profile path: %w", err)
	}

	return resolvedPath, nil
}

// ClientIDDigest returns the SHA-256 hex digest of an OAuth client ID.
//
// Managed credentials store this digest so Clyde skips tokens minted for a
// different OAuth client configuration.
//
// Results:
//   - digest: lowercase hex SHA-256 string, or empty when the input is blank.
func ClientIDDigest(clientID string) string {
	trimmed := strings.TrimSpace(clientID)
	if trimmed == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(trimmed))

	return hex.EncodeToString(sum[:])
}

// NewManagedStore builds a credential store backed by Clyde's state file for
// the default profile.
//
// When an expected client ID is provided, mismatched digests are skipped so
// callers can fall back or prompt for a fresh sign-in.
//
// Results:
//   - store: managed token reader labeled "clyde".
func NewManagedStore(stateDir string, expectedClientID string) ManagedStore {
	return ManagedStore{
		path:                 ManagedTokenPath(stateDir),
		profile:              authprofile.DefaultProfile,
		expectedClientDigest: ClientIDDigest(expectedClientID),
	}
}

// NewManagedProfileStore builds a credential store backed by the managed file
// for one validated Antigravity login profile.
//
// An empty state directory disables managed token reads when profile is the
// default profile and returns an error for named profiles.
//
// Results:
//   - store: managed token reader scoped to the requested profile.
//   - error: invalid profile ID or missing state directory for a named profile.
func NewManagedProfileStore(
	stateDir string,
	profile authprofile.ProfileID,
	expectedClientID string,
) (ManagedStore, error) {
	parsed, err := resolveProfile(profile)
	if err != nil {
		return ManagedStore{}, err
	}

	if strings.TrimSpace(stateDir) == "" {
		if parsed != authprofile.DefaultProfile {
			return ManagedStore{}, errEmptyStateDir
		}

		return ManagedStore{
			path:                 "",
			profile:              parsed,
			expectedClientDigest: ClientIDDigest(expectedClientID),
		}, nil
	}

	targetPath, err := ManagedProfileTokenPath(stateDir, parsed)
	if err != nil {
		return ManagedStore{}, err
	}

	return ManagedStore{
		path:                 targetPath,
		profile:              parsed,
		expectedClientDigest: ClientIDDigest(expectedClientID),
	}, nil
}

// Source returns the label for Clyde's managed Antigravity token store.
//
// The default profile reports "clyde". Named profiles report "clyde:<profile>"
// so diagnostics and credential fingerprints stay distinct per login.
//
// Results:
//   - label: "clyde" for default, or "clyde:<profile>" for named profiles.
func (store ManagedStore) Source() string {
	if store.profile == "" || store.profile == authprofile.DefaultProfile {
		return ManagedSourceLabel
	}

	return ManagedSourceLabel + ":" + store.profile.String()
}

// Read loads and validates Clyde's managed Antigravity token document.
//
// An absent file or a client ID digest mismatch returns a nil document so
// callers can fall back to provider-owned stores.
//
// Results:
//   - document: parsed OAuth login document, or nil when absent or mismatched.
//   - error: unreadable file or malformed JSON payload.
func (store ManagedStore) Read(ctx context.Context) (*Document, error) {
	if store.path == "" {
		return nil, nil
	}

	data, err := os.ReadFile(store.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read managed Antigravity token file: %w", err)
	}

	document, err := parseDocument(data)
	if err != nil {
		return nil, err
	}

	if store.expectedClientDigest != "" &&
		document.ClientIDSHA256 != "" &&
		document.ClientIDSHA256 != store.expectedClientDigest {
		slog.WarnContext(
			ctx,
			"antigravity.credential_source.client_id_mismatch",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return nil, nil
	}

	return document, nil
}

// WriteManagedDocument writes the default Antigravity login atomically with
// 0600 mode.
//
// Parent directories are created with mode 0700 and temporary files are
// renamed into place so readers never observe partial JSON.
//
// Results:
//   - written path: absolute or cleaned destination file path on disk.
//   - error: empty state directory, missing tokens, or filesystem error.
func WriteManagedDocument(stateDir string, document Document) (string, error) {
	return WriteManagedProfileDocument(stateDir, authprofile.DefaultProfile, document)
}

// WriteManagedProfileDocument writes one Antigravity login profile atomically
// with 0600 file permissions inside 0700 directories.
//
// The default profile writes to <stateDir>/antigravity/oauth-token.json. Named
// profiles write through the shared authprofile store.
//
// Results:
//   - written path: destination file path on disk.
//   - error: empty state dir, invalid profile, missing tokens, or I/O error.
func WriteManagedProfileDocument(
	stateDir string,
	profile authprofile.ProfileID,
	document Document,
) (string, error) {
	targetPath, err := ManagedProfileTokenPath(stateDir, profile)
	if err != nil {
		return "", err
	}

	parsed, err := resolveProfile(profile)
	if err != nil {
		return "", err
	}

	if document.Token == nil ||
		(document.Token.AccessToken == "" && document.Token.RefreshToken == "") {
		return "", errMissingOAuthTokens
	}

	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		slog.Warn(
			"antigravity.credential_source.encode_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("encode Antigravity token document: %w", err)
	}

	encoded = append(encoded, '\n')
	if parsed != authprofile.DefaultProfile {
		store, storeErr := authprofile.NewStore(stateDir, ProviderKey)
		if storeErr != nil {
			return "", fmt.Errorf("open Antigravity profile store: %w", storeErr)
		}

		writtenPath, writeErr := store.Write(parsed, encoded)
		if writeErr != nil {
			slog.Warn(
				"antigravity.credential_source.profile_write_failed",
				"concern",
				"adapter.providers.antigravity.oauth",
				"profile",
				parsed.String(),
			)

			return "", fmt.Errorf("write Antigravity profile token file: %w", writeErr)
		}

		slog.Info(
			"antigravity.credential_source.saved",
			"concern",
			"adapter.providers.antigravity.oauth",
			"profile",
			parsed.String(),
		)

		return writtenPath, nil
	}

	return writeManagedDefaultFile(targetPath, encoded)
}

func writeManagedDefaultFile(targetPath string, encoded []byte) (string, error) {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		slog.Warn(
			"antigravity.credential_source.mkdir_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("create Antigravity token directory: %w", err)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		slog.Warn(
			"antigravity.credential_source.mkdir_chmod_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("set Antigravity token directory permissions: %w", err)
	}

	tempFile, err := os.CreateTemp(dir, ".oauth-token-*.tmp")
	if err != nil {
		slog.Warn(
			"antigravity.credential_source.temp_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("create temporary Antigravity token file: %w", err)
	}

	tempPath := tempFile.Name()
	cleanup := func() { _ = os.Remove(tempPath) }

	if err := tempFile.Chmod(0o600); err != nil {
		_ = tempFile.Close()
		cleanup()
		slog.Warn(
			"antigravity.credential_source.chmod_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("set Antigravity token permissions: %w", err)
	}

	if _, err := tempFile.Write(encoded); err != nil {
		_ = tempFile.Close()
		cleanup()
		slog.Warn(
			"antigravity.credential_source.write_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("write temporary Antigravity token file: %w", err)
	}

	if err := tempFile.Close(); err != nil {
		cleanup()
		slog.Warn(
			"antigravity.credential_source.close_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("close temporary Antigravity token file: %w", err)
	}

	if err := os.Rename(tempPath, targetPath); err != nil {
		cleanup()
		slog.Warn(
			"antigravity.credential_source.rename_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("replace Antigravity token file: %w", err)
	}

	slog.Info(
		"antigravity.credential_source.saved",
		"concern",
		"adapter.providers.antigravity.oauth",
		"profile",
		authprofile.DefaultProfile.String(),
	)

	return targetPath, nil
}

// RemoveManagedDocument deletes Clyde's managed default Antigravity token file.
//
// Provider-owned Keychain entries and ~/.gemini token files stay untouched.
//
// Results:
//   - removed flag: true when a file was deleted, false when already absent.
//   - error: empty state directory or filesystem removal failure.
func RemoveManagedDocument(stateDir string) (bool, error) {
	return RemoveManagedProfileDocument(stateDir, authprofile.DefaultProfile)
}

// RemoveManagedProfileDocument deletes one managed Antigravity login profile
// file without modifying provider-owned stores or other profiles.
//
// Removing an absent profile returns removed=false and a nil error.
//
// Results:
//   - removed flag: true when an existing file was deleted.
//   - error: empty state directory, invalid profile, or removal failure.
func RemoveManagedProfileDocument(stateDir string, profile authprofile.ProfileID) (bool, error) {
	targetPath, err := ManagedProfileTokenPath(stateDir, profile)
	if err != nil {
		return false, err
	}

	parsed, err := resolveProfile(profile)
	if err != nil {
		return false, err
	}

	if parsed != authprofile.DefaultProfile {
		store, storeErr := authprofile.NewStore(stateDir, ProviderKey)
		if storeErr != nil {
			return false, fmt.Errorf("open Antigravity profile store: %w", storeErr)
		}

		deleted, deleteErr := store.Delete(parsed)
		if deleteErr != nil {
			return false, fmt.Errorf("delete Antigravity profile token file: %w", deleteErr)
		}

		return deleted, nil
	}

	err = os.Remove(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		slog.Warn(
			"antigravity.credential_source.remove_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return false, fmt.Errorf("remove managed Antigravity token file: %w", err)
	}

	return true, nil
}

// ListManagedProfiles returns sorted identifiers for all managed Antigravity
// login profiles stored under stateDir.
//
// The default profile is included when <stateDir>/antigravity/oauth-token.json
// exists. Named profiles are read from the shared authprofile store.
//
// Results:
//   - profiles: sorted list of stored ProfileIDs.
//   - error: empty state directory or directory inspection failure.
func ListManagedProfiles(stateDir string) ([]authprofile.ProfileID, error) {
	defaultPath := ManagedTokenPath(stateDir)
	if defaultPath == "" {
		return nil, errEmptyStateDir
	}

	var profiles []authprofile.ProfileID
	info, err := os.Stat(defaultPath)
	if err == nil && !info.IsDir() {
		profiles = append(profiles, authprofile.DefaultProfile)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn(
			"antigravity.credential_source.list_stat_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"err",
			err,
		)

		return nil, fmt.Errorf("stat default Antigravity token file: %w", err)
	}

	store, err := authprofile.NewStore(stateDir, ProviderKey)
	if err != nil {
		return nil, fmt.Errorf("open Antigravity profile store: %w", err)
	}

	stored, err := store.List()
	if err != nil {
		return nil, fmt.Errorf("list Antigravity profile token files: %w", err)
	}

	for _, profile := range stored {
		if profile == authprofile.DefaultProfile {
			continue
		}

		profiles = append(profiles, profile)
	}

	slices.Sort(profiles)

	return profiles, nil
}
