package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
	antigravitymitm "goodkind.io/clyde/internal/providers/antigravity/mitmcontrib"
	claudemitm "goodkind.io/clyde/internal/providers/claude/mitmcontrib"
	"goodkind.io/clyde/internal/wireseed"
)

func startCaptureWriter(
	ctx context.Context,
	runtime *runtimeServices,
	cfg *config.Config,
	log *slog.Logger,
) {
	store := runtime.captureStore
	if store == nil {
		return
	}

	runtime.startWorker(
		ctx,
		log,
		"capture_store.writer",
		"mitm.capture.writer_panic",
		func(workerContext context.Context) {
			if !openCaptureWriter(workerContext, store, cfg, log) {
				return
			}

			seedBuiltinBaselines(workerContext, store, log)
			runLegacyCaptureImport(workerContext, store, log)
			store.RunRetention(workerContext)
		},
	)
}

func openCaptureWriter(
	ctx context.Context,
	store *capture.Store,
	cfg *config.Config,
	log *slog.Logger,
) bool {
	waitStartedAt := clock.Now()
	deadline := time.NewTimer(predecessorExitMaxWait)
	defer deadline.Stop()

	predecessorExited := awaitSupervisedPredecessorExit(ctx, log, deadline.C)
	waited := clock.Since(waitStartedAt)
	if ctx.Err() != nil {
		return false
	}

	if err := store.StartWriter(ctx); err != nil {
		log.ErrorContext(
			ctx,
			"mitm.capture.writer_start_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"dir",
			cfg.MITM.CaptureDir,
			"err",
			err,
		)

		return false
	}

	log.InfoContext(
		ctx,
		"mitm.capture.writer_started",
		"concern",
		"process.daemon.lifecycle",
		"component",
		"daemon",
		"dir",
		cfg.MITM.CaptureDir,
		"waited_ms",
		waited.Milliseconds(),
		"predecessor_exited",
		predecessorExited,
	)

	return true
}

func seedBuiltinBaselines(ctx context.Context, store *capture.Store, log *slog.Logger) {
	seeds := wireseed.Registry{}
	seeds.Register(claudemitm.WireSeed)
	seeds.Register(antigravitymitm.WireSeed)

	if err := mitm.SeedBuiltinBaselines(ctx, store, seeds.Seeds()); err != nil {
		log.WarnContext(
			ctx,
			"daemon.builtin_baseline_seed_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)
	}
}

func runLegacyCaptureImport(ctx context.Context, store *capture.Store, log *slog.Logger) {
	if err := store.RunLegacyImport(ctx); err != nil {
		log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)
	}
}

// openMITMCaptureStore maps the typed capture-store config into the capture
// package's Config and opens the shared SQLite sink on the daemon-lifetime
// context. Config loading resolves retention defaults before opening the store.
func openMITMCaptureStore(
	ctx context.Context,
	cfg *config.Config,
	log *slog.Logger,
) (*capture.Store, error) {
	deadline, err := cfg.MITM.CaptureStore.RecordingDeadline()
	if err != nil {
		log.ErrorContext(ctx, "daemon.capture_recording_deadline_invalid", "err", err)
		return nil, fmt.Errorf("open capture store recording policy: %w", err)
	}

	dbPath := cfg.MITM.CaptureStore.DBPath
	for _, directory := range []string{filepath.Dir(dbPath), cfg.MITM.CaptureDir} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			log.ErrorContext(
				ctx,
				"daemon.capture_store_directory_failed",
				"directory",
				directory,
				"err",
				err,
			)

			return nil, fmt.Errorf("create capture store directory %s: %w", directory, err)
		}
	}

	store, err := capture.Open(
		ctx,
		capture.Config{
			RecordingDisabled: deadline.IsZero(),
			RedactionDisabled: !cfg.MITM.CaptureStore.RedactionEnabled(),
			RecordingUntil:    deadline,
			RetentionResolved: true,
			Dir:               cfg.MITM.CaptureDir,
			Now:               clock.Now,
			LegacyDBPath:      dbPath,
			MaxBodyBytes:      cfg.MITM.CaptureStore.MaxBodyBytes,
			RetentionMaxAge:   cfg.MITM.CaptureStore.RetentionMaxAge.AsDuration(),
			RetentionMaxBytes: cfg.MITM.CaptureStore.RetentionMaxBytes,
			RetentionInterval: cfg.MITM.CaptureStore.RetentionInterval.AsDuration(),
			QueueDepth:        0,
		},
		log,
	)
	if err != nil {
		log.ErrorContext(ctx, "daemon.capture_store_open_failed", "db_path", dbPath, "err", err)
		return nil, fmt.Errorf("open capture store %s: %w", dbPath, err)
	}

	log.InfoContext(
		ctx,
		"daemon.capture_store.opened",
		"recording_enabled",
		store.RecordingEnabled(),
		"record_until",
		cfg.MITM.CaptureStore.RecordUntil,
	)

	return store, nil
}
