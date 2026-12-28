package slogger

import (
	"log/slog"

	"goodkind.io/gklog"
)

// RotationPolicy is the resolved file rotation budget for one slogger-owned
// file sink. Config packages own schema defaults; slogger only converts this
// narrow input to the gklog runtime type.
type RotationPolicy struct {
	Enabled    bool
	MaxSizeMB  int
	MaxBackups int
	MaxAgeDays int
	Compress   *bool
}

// FileSinkPolicy describes the process-wide JSONL sink that SetupWithPolicy
// should install.
type FileSinkPolicy struct {
	Enabled  bool
	Path     string
	Rotation RotationPolicy
}

// ConcernPolicy describes optional concern-specific sink behavior.
type ConcernPolicy struct {
	Enabled  *bool
	Level    *slog.Level
	Rotation *RotationPolicy
}

// SetupPolicy is the resolved slogger setup contract. It is intentionally
// smaller than config.LoggingConfig so a separate resolver can own schema
// loading, defaulting, and validation.
type SetupPolicy struct {
	// ActivityRoot selects the daemon worker's private state directory.
	// Other commands leave it empty.
	ActivityRoot string
	Level        slog.Level
	ProcessSink  FileSinkPolicy
	// ProcessMessages lists messages that the process log stores even when
	// they have a concern. A reader of the process log declares them.
	ProcessMessages  []string
	ConcernRoot      string
	ConcernPolicies  map[string]ConcernPolicy
	TranscriptPolicy TranscriptPolicy
	InventoryPolicy  InventoryPolicy
	CleanupPolicy    CleanupPolicy
}

// InventoryPolicy describes the lightweight inventory index sink.
type InventoryPolicy struct {
	Enabled  bool
	Root     string
	Rotation RotationPolicy
}

// CleanupPolicy controls retention across Clyde-owned log files.
type CleanupPolicy struct {
	Enabled bool
	Root    string
	// Roots lists additional owned directory trees.
	Roots []string
	// Paths lists exact owned files outside the roots, including their archives.
	Paths []string
	// KeepInPlacePaths lists open archives that cleanup must compact in place.
	KeepInPlacePaths []string
	// ProtectedPaths lists files counted in the budget but never changed.
	ProtectedPaths []string
	// RetainedOpenBytes counts unlinked log bytes still retained by open files.
	RetainedOpenBytes int64
	// RetainedOpenFiles counts unique unlinked log files still open.
	RetainedOpenFiles int
	MaxAgeDays        int
	MaxBackups        int
	MaxTotalMB        int
}

// TranscriptPolicy describes the transcript router inputs that slogger needs.
type TranscriptPolicy struct {
	Enabled  bool
	Rotation RotationPolicy
}

func rotationConfig(policy RotationPolicy) gklog.RotationConfig {
	return gklog.RotationConfig{
		MaxSizeMB:  policy.MaxSizeMB,
		MaxBackups: policy.MaxBackups,
		MaxAgeDays: policy.MaxAgeDays,
		Compress:   policy.Compress,
	}
}
