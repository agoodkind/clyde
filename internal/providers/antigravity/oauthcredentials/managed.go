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
	"strings"
)

const (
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
	expectedClientDigest string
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

// NewManagedStore builds a credential store backed by Clyde's state file.
//
// When an expected client ID is provided, mismatched digests are skipped so
// callers can fall back or prompt for a fresh sign-in.
//
// Results:
//   - store: managed token reader labeled "clyde".
func NewManagedStore(stateDir string, expectedClientID string) ManagedStore {
	return ManagedStore{
		path:                 ManagedTokenPath(stateDir),
		expectedClientDigest: ClientIDDigest(expectedClientID),
	}
}

// Source returns the label for Clyde's managed Antigravity token store.
//
// Status and diagnostic output report this label when credentials load from
// Clyde's state directory.
//
// Results:
//   - label: always returns "clyde".
func (store ManagedStore) Source() string { return ManagedSourceLabel }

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

// WriteManagedDocument writes an Antigravity login atomically with 0600 mode.
//
// Parent directories are created with mode 0700 and temporary files are
// renamed into place so readers never observe partial JSON.
//
// Results:
//   - written path: absolute or cleaned destination file path on disk.
//   - error: empty state directory, missing tokens, or filesystem error.
func WriteManagedDocument(stateDir string, document Document) (string, error) {
	targetPath := ManagedTokenPath(stateDir)
	if targetPath == "" {
		return "", errEmptyStateDir
	}

	if document.Token == nil ||
		(document.Token.AccessToken == "" && document.Token.RefreshToken == "") {
		return "", errMissingOAuthTokens
	}

	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		slog.Warn(
			"antigravity.credential_source.mkdir_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("create Antigravity token directory: %w", err)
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
	)

	return targetPath, nil
}

// RemoveManagedDocument deletes Clyde's managed Antigravity token file.
//
// Provider-owned Keychain entries and ~/.gemini token files stay untouched.
//
// Results:
//   - removed flag: true when a file was deleted, false when already absent.
//   - error: empty state directory or filesystem removal failure.
func RemoveManagedDocument(stateDir string) (bool, error) {
	targetPath := ManagedTokenPath(stateDir)
	if targetPath == "" {
		return false, errEmptyStateDir
	}

	err := os.Remove(targetPath)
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
