package anthropic

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/uuid"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/providers/claude/oauthcredentials"
)

const anthropicDeviceIDFile = "device_id"

// Identity carries the three IDs claude-cli serializes into
// metadata.user_id. The wire form is a JSON-encoded string of
// MetadataUserID.
type Identity struct {
	DeviceID    string
	AccountUUID string
	SessionID   string
}

// EncodeUserID returns the JSON string claude-cli puts at
// metadata.user_id.
func (i Identity) EncodeUserID() string {
	if i.DeviceID == "" && i.AccountUUID == "" && i.SessionID == "" {
		return ""
	}

	encoded, err := json.Marshal(MetadataUserID(i))
	if err != nil {
		return ""
	}

	return string(encoded)
}

var (
	deviceOnce  sync.Once
	deviceID    string
	errDeviceID error
)

// DeviceID returns a stable per-machine identifier persisted under
// XDG_STATE_HOME (default ~/.local/state). The value is a sha256 hex
// digest of a one-time-generated UUID, matching claude-cli's hex
// device_id shape (64 hex chars).
func DeviceID() (string, error) {
	deviceOnce.Do(func() {
		deviceID, errDeviceID = readOrGenerateDeviceID()
	})

	return deviceID, errDeviceID
}

func readOrGenerateDeviceID() (string, error) {
	log := anthropicRequestLog.Logger()
	dir := filepath.Join(config.DefaultStateDir(), "adapter", "anthropic")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Warn(
			"anthropic.identity.device_dir_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic_identity",
			"path",
			dir,
			"err",
			err.Error(),
		)

		return "", fmt.Errorf("create device dir: %w", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", fmt.Errorf("open device dir root: %w", err)
	}
	defer root.Close()
	if data, err := root.ReadFile(anthropicDeviceIDFile); err == nil {
		if v := strings.TrimSpace(string(data)); v != "" {
			return v, nil
		}
	}

	seed := uuid.NewString()
	sum := sha256.Sum256([]byte(seed))
	id := hex.EncodeToString(sum[:])
	if err := root.WriteFile(anthropicDeviceIDFile, []byte(id), 0o600); err != nil {
		log.Warn(
			"anthropic.identity.device_id_write_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic_identity",
			"path",
			filepath.Join(dir, anthropicDeviceIDFile),
			"err",
			err.Error(),
		)

		return "", fmt.Errorf("persist device_id: %w", err)
	}

	return id, nil
}

// AccountUUIDFromClaudeConfig reads the Claude state file
// (CLAUDE_CONFIG_DIR/.claude.json when CLAUDE_CONFIG_DIR is set, otherwise
// ~/.claude.json) and returns oauthAccount.accountUuid. This mirrors where
// claude-cli reads its own account_uuid from for the metadata.user_id payload.
// Returns empty string and a non-nil error when the file is missing,
// unreadable, or has no oauthAccount entry.
func AccountUUIDFromClaudeConfig() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		slog.Warn(
			"adapter.anthropic.identity.user_home_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"err",
			err,
		)

		return "", fmt.Errorf("user home dir: %w", err)
	}

	path := oauthcredentials.ResolveConfigFilePath(home, os.Getenv(claudeConfigDirEnv))
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("open claude config dir %s: %w", filepath.Dir(path), err)
	}
	defer root.Close()

	raw, err := root.ReadFile(filepath.Base(path))
	if err != nil {
		return "", fmt.Errorf("read claude config %s: %w", path, err)
	}

	var doc struct {
		OAuthAccount struct {
			AccountUUID string `json:"accountUuid"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("unmarshal claude config %s: %w", path, err)
	}

	return strings.TrimSpace(doc.OAuthAccount.AccountUUID), nil
}
