package codexstore

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"goodkind.io/clyde/internal/homedir"
)

const (
	codexHomeEnv           = "CODEX_HOME"
	codexSQLiteHomeEnv     = "CODEX_SQLITE_HOME"
	sessionsSubdir         = "sessions"
	archivedSessionsSubdir = "archived_sessions"
	sessionIndexFilename   = "session_index.jsonl"
)

// StorePaths mirrors the durable Codex rollout store layout from
// clyde-research/codex/codex-rs/rollout/src/lib.rs and core config.
type StorePaths struct {
	CodexHome           string
	SQLiteHome          string
	SessionsDir         string
	ArchivedSessionsDir string
	SessionIndexPath    string
}

// ResolveStorePaths resolves the Codex data roots Clyde needs for local
// rollout discovery and cleanup.
func ResolveStorePaths(ctx context.Context, codexHome, sqliteHome string) (StorePaths, error) {
	home, err := resolveCodexHome(ctx, codexHome)
	if err != nil {
		return StorePaths{}, err
	}

	sqlite := strings.TrimSpace(sqliteHome)
	if sqlite == "" {
		sqlite = strings.TrimSpace(os.Getenv(codexSQLiteHomeEnv))
	}

	if sqlite == "" {
		sqlite = home
	}

	if abs, err := filepath.Abs(sqlite); err == nil {
		sqlite = abs
	}

	return StorePaths{
		CodexHome:           home,
		SQLiteHome:          filepath.Clean(sqlite),
		SessionsDir:         filepath.Join(home, sessionsSubdir),
		ArchivedSessionsDir: filepath.Join(home, archivedSessionsSubdir),
		SessionIndexPath:    filepath.Join(home, sessionIndexFilename),
	}, nil
}

// ResolveStorePathsFromEnv uses CODEX_HOME when set and otherwise falls back
// to ~/.codex, matching Codex's documented home resolution.
func ResolveStorePathsFromEnv(ctx context.Context) (StorePaths, error) {
	return ResolveStorePaths(ctx, os.Getenv(codexHomeEnv), os.Getenv(codexSQLiteHomeEnv))
}

func resolveCodexHome(ctx context.Context, value string) (string, error) {
	home := strings.TrimSpace(value)
	if home == "" {
		home = strings.TrimSpace(os.Getenv(codexHomeEnv))
	}

	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			slog.ErrorContext(
				ctx,
				"codex.store.home_resolve_failed",
				"concern",
				"providers.codex.store",
				"err",
				err,
			)

			return "", fmt.Errorf("resolve codex home: %w", err)
		}

		home = filepath.Join(userHome, ".codex")
	}

	if len(home) > 0 && home[0] == '~' {
		if _, err := os.UserHomeDir(); err != nil {
			slog.ErrorContext(
				ctx,
				"codex.store.home_expand_failed",
				"concern",
				"providers.codex.store",
				"err",
				err,
			)

			return "", fmt.Errorf("expand codex home: %w", err)
		}

		home = homedir.Expand(home)
	}

	if abs, err := filepath.Abs(home); err == nil {
		home = abs
	}

	return filepath.Clean(home), nil
}

func rolloutRoots(paths StorePaths) []rolloutRoot {
	return []rolloutRoot{
		{Path: paths.SessionsDir, Archived: false},
		{Path: paths.ArchivedSessionsDir, Archived: true},
	}
}

type rolloutRoot struct {
	Path     string
	Archived bool
}
