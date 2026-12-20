package authprofile

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// AuthDirName is the subdirectory under Clyde's state dir for login
	// profile files.
	AuthDirName = "auth"
	// ProfilesDirName is the per-provider subdirectory storing profile JSON
	// files.
	ProfilesDirName = "profiles"

	profileFileExtension = ".json"
	profileDirPerm       = 0o700
	profileFilePerm      = 0o600
)

// RootDir returns the root directory storing all managed login profiles.
//
// An empty state directory returns an empty string so callers can disable
// managed profile storage cleanly.
//
// Results:
//   - dir: cleaned <stateDir>/auth path, or empty when stateDir is blank.
func RootDir(stateDir string) string {
	trimmed := strings.TrimSpace(stateDir)
	if trimmed == "" {
		return ""
	}

	return filepath.Join(filepath.Clean(trimmed), AuthDirName)
}

// Store persists opaque credential payloads per named profile for one
// provider under Clyde's state directory.
type Store struct {
	stateDir string
	provider ProviderKey
}

// NewStore builds a named profile store for one provider.
//
// Both stateDir and provider are validated up front so later file reads and
// writes stay confined to <stateDir>/auth/<provider>/profiles.
//
// Results:
//   - store: initialized Store ready for profile reads and writes.
//   - error: ErrEmptyStateDir or ErrInvalidProviderKey on invalid input.
func NewStore(stateDir string, provider ProviderKey) (Store, error) {
	trimmedDir := strings.TrimSpace(stateDir)
	if trimmedDir == "" {
		return Store{stateDir: "", provider: ""}, ErrEmptyStateDir
	}

	parsedProvider, err := ParseProviderKey(provider.String())
	if err != nil {
		return Store{stateDir: "", provider: ""}, err
	}

	return Store{
		stateDir: filepath.Clean(trimmedDir),
		provider: parsedProvider,
	}, nil
}

// Provider returns the provider key that owns this store.
//
// Callers use this identifier for status diagnostics and logging.
//
// Results:
//   - provider: validated provider key for this store.
func (store Store) Provider() ProviderKey {
	return store.provider
}

// Dir returns the directory storing JSON files for this provider's profiles.
//
// The directory path follows <stateDir>/auth/<provider>/profiles.
//
// Results:
//   - dir: absolute or cleaned directory path for profile files.
func (store Store) Dir() string {
	if store.stateDir == "" || store.provider == "" {
		return ""
	}

	return filepath.Join(RootDir(store.stateDir), store.provider.String(), ProfilesDirName)
}

// Path resolves the credential file path for one named profile.
//
// The profile identifier is validated before joining so callers cannot
// escape the provider's profile directory.
//
// Results:
//   - path: <stateDir>/auth/<provider>/profiles/<profile>.json file path.
//   - error: ErrEmptyStateDir, ErrInvalidProviderKey, or ErrInvalidProfileID.
func (store Store) Path(profile ProfileID) (string, error) {
	if store.stateDir == "" {
		return "", ErrEmptyStateDir
	}

	if !store.provider.Valid() {
		return "", ErrInvalidProviderKey
	}

	parsedProfile, err := ParseProfileID(profile.String())
	if err != nil {
		return "", err
	}

	return filepath.Join(store.Dir(), parsedProfile.String()+profileFileExtension), nil
}

// Read loads the raw credential bytes stored for one named profile.
//
// A missing profile file returns found=false with a nil error so callers
// can distinguish unconfigured profiles from I/O failures.
//
// Results:
//   - payload: raw stored bytes when found, or nil when absent.
//   - found: true when the profile file exists on disk.
//   - error: validation error or filesystem read error.
func (store Store) Read(profile ProfileID) ([]byte, bool, error) {
	targetPath, err := store.Path(profile)
	if err != nil {
		return nil, false, err
	}

	// #nosec G304 -- targetPath is constructed from validated provider and profile slugs under store.Dir().
	data, err := os.ReadFile(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}

	if err != nil {
		slog.Warn(
			"authprofile.store.read_failed",
			"provider",
			store.provider.String(),
			"profile",
			profile.String(),
			"err",
			err,
		)

		return nil, false, fmt.Errorf("read auth profile %s/%s: %w", store.provider, profile, err)
	}

	return data, true, nil
}

// Write atomically persists one named profile's credential payload with
// 0600 permissions inside 0700 parent directories.
//
// Existing files are replaced through a temporary staging file and rename
// so concurrent readers never observe partial writes.
//
// Results:
//   - path: final path of the written credential file.
//   - error: validation error or filesystem write error.
func (store Store) Write(profile ProfileID, payload []byte) (string, error) {
	targetPath, err := store.Path(profile)
	if err != nil {
		return "", err
	}

	if len(payload) == 0 {
		return "", ErrEmptyPayload
	}

	if err := store.ensureDirectories(); err != nil {
		return "", err
	}

	tempFile, err := os.CreateTemp(store.Dir(), ".profile-"+profile.String()+"-*.tmp")
	if err != nil {
		slog.Warn(
			"authprofile.store.temp_create_failed",
			"provider",
			store.provider.String(),
			"profile",
			profile.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("create temp auth profile %s/%s: %w", store.provider, profile, err)
	}

	tempPath := tempFile.Name()
	cleanupTemp := func() {
		_ = os.Remove(tempPath)
	}

	if err := writeAndCloseTempFile(tempFile, payload); err != nil {
		cleanupTemp()
		slog.Warn(
			"authprofile.store.temp_write_failed",
			"provider",
			store.provider.String(),
			"profile",
			profile.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("write temp auth profile %s/%s: %w", store.provider, profile, err)
	}

	if err := os.Rename(tempPath, targetPath); err != nil {
		cleanupTemp()
		slog.Warn(
			"authprofile.store.rename_failed",
			"provider",
			store.provider.String(),
			"profile",
			profile.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("replace auth profile %s/%s: %w", store.provider, profile, err)
	}

	return targetPath, nil
}

// Delete removes one named profile file from disk.
//
// Removing an absent profile returns deleted=false and a nil error so
// logout commands stay idempotent.
//
// Results:
//   - deleted: true when an existing profile file was removed.
//   - error: validation error or filesystem removal error.
func (store Store) Delete(profile ProfileID) (bool, error) {
	targetPath, err := store.Path(profile)
	if err != nil {
		return false, err
	}

	err = os.Remove(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		slog.Warn(
			"authprofile.store.delete_failed",
			"provider",
			store.provider.String(),
			"profile",
			profile.String(),
			"err",
			err,
		)

		return false, fmt.Errorf("delete auth profile %s/%s: %w", store.provider, profile, err)
	}

	return true, nil
}

// List returns all valid profile identifiers stored for this provider.
//
// Hidden staging files and directories are ignored. A missing profiles
// directory returns an empty slice and a nil error.
//
// Results:
//   - profiles: sorted list of stored ProfileIDs.
//   - error: validation error or directory read error.
func (store Store) List() ([]ProfileID, error) {
	if store.stateDir == "" {
		return nil, ErrEmptyStateDir
	}

	if !store.provider.Valid() {
		return nil, ErrInvalidProviderKey
	}

	entries, err := os.ReadDir(store.Dir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		slog.Warn("authprofile.store.list_failed", "provider", store.provider.String(), "err", err)

		return nil, fmt.Errorf("list auth profiles for %s: %w", store.provider, err)
	}

	profiles := make([]ProfileID, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, profileFileExtension) {
			continue
		}

		stem := strings.TrimSuffix(name, profileFileExtension)
		parsedProfile, parseErr := ParseProfileID(stem)
		if parseErr != nil {
			continue
		}

		profiles = append(profiles, parsedProfile)
	}

	slices.Sort(profiles)

	return profiles, nil
}

func (store Store) ensureDirectories() error {
	authRoot := RootDir(store.stateDir)
	providerDir := filepath.Join(authRoot, store.provider.String())

	profileDir := store.Dir()
	for _, dir := range []string{authRoot, providerDir, profileDir} {
		if err := os.MkdirAll(dir, profileDirPerm); err != nil {
			slog.Warn(
				"authprofile.store.mkdir_failed",
				"provider",
				store.provider.String(),
				"err",
				err,
			)

			return fmt.Errorf("create auth profile directory: %w", err)
		}

		if err := os.Chmod(dir, profileDirPerm); err != nil {
			slog.Warn(
				"authprofile.store.chmod_dir_failed",
				"provider",
				store.provider.String(),
				"err",
				err,
			)

			return fmt.Errorf("set permissions on auth profile directory: %w", err)
		}
	}

	return nil
}

func writeAndCloseTempFile(file *os.File, payload []byte) error {
	if err := file.Chmod(profileFilePerm); err != nil {
		_ = file.Close()
		slog.Warn("authprofile.store.chmod_temp_failed", "err", err)

		return fmt.Errorf("chmod temp auth profile: %w", err)
	}

	if _, err := file.Write(payload); err != nil {
		_ = file.Close()
		slog.Warn("authprofile.store.write_bytes_failed", "err", err)

		return fmt.Errorf("write auth profile bytes: %w", err)
	}

	if err := file.Sync(); err != nil {
		_ = file.Close()
		slog.Warn("authprofile.store.sync_failed", "err", err)

		return fmt.Errorf("sync temp auth profile: %w", err)
	}

	if err := file.Close(); err != nil {
		slog.Warn("authprofile.store.close_failed", "err", err)

		return fmt.Errorf("close temp auth profile: %w", err)
	}

	return nil
}
