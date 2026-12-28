package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"goodkind.io/clyde/internal/adapter/anthropic"
	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/logpolicy"
	"goodkind.io/clyde/internal/slogger"
)

// storageRetentionInterval limits how often a pass lists every log folder. Logs
// can exceed their size budget between two passes.
const storageRetentionInterval = 30 * time.Second

func startStorageRetention(
	ctx context.Context,
	log *slog.Logger,
	runtime *runtimeServices,
	metrics *metricsRollupWorker,
) {
	runtime.startWorker(
		ctx,
		log,
		"storage.retention",
		"daemon.retention.panic",
		func(workerContext context.Context) {
			if !awaitSupervisedPredecessorExit(workerContext, log, nil) {
				return
			}

			runLogRetention(workerContext, log, runtime, metrics)
		},
	)
}

func runLogRetention(
	ctx context.Context,
	log *slog.Logger,
	runtime *runtimeServices,
	metrics *metricsRollupWorker,
) {
	repeatRetention(
		ctx,
		func() {
			if err := retainDaemonLogs(ctx, runtime.currentConfig.Load(), metrics); err != nil &&
				ctx.Err() == nil {
				log.WarnContext(
					ctx,
					"daemon.log_cleanup.failed",
					"concern",
					"daemon.workers",
					"err",
					err,
				)
			}
		},
	)
}

// repeatRetention runs a pass at once and then at each interval.
func repeatRetention(ctx context.Context, pass func()) {
	ticker := time.NewTicker(storageRetentionInterval)
	defer ticker.Stop()

	for {
		pass()

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func retainDaemonLogs(ctx context.Context, cfg *config.Config, metrics *metricsRollupWorker) error {
	setup, err := logpolicy.ResolveSloggerSetup(*cfg, slogger.ProcessRoleDaemon)
	if err != nil {
		slog.WarnContext(ctx, "daemon.retention.log_policy_failed", "err", err)
		return fmt.Errorf("resolve log retention: %w", err)
	}

	if !setup.CleanupPolicy.Enabled {
		return nil
	}

	stateDirectory := config.DefaultStateDir()
	setup.CleanupPolicy.Root = setup.ConcernRoot
	setup.CleanupPolicy.Paths = append(
		setup.CleanupPolicy.Paths,
		slogger.DefaultProcessPath(cfg.Logging, slogger.ProcessRoleCLI),
		slogger.DefaultProcessPath(cfg.Logging, slogger.ProcessRoleDaemon),
		anthropic.LogPath(),
		adaptercodex.LogPath(),
		filepath.Join(stateDirectory, "audit.jsonl"),
		filepath.Join(stateDirectory, "daemon.log"),
		metricsRollupPath(),
	)
	setup.CleanupPolicy.Roots = append(
		setup.CleanupPolicy.Roots,
		slogger.DefaultConcernRoot(cfg.Logging, slogger.ProcessRoleCLI),
		filepath.Join(cfg.MITM.CaptureDir, "raw"),
		filepath.Join(cfg.MITM.CaptureDir, "drift"),
		filepath.Join(stateDirectory, "mitm-drift"),
	)

	for _, spec := range config.LoggingSinkSpecs() {
		if override, ok := cfg.Logging.Sinks.Override(spec.Name); ok && override.Path != "" {
			setup.CleanupPolicy.Paths = append(setup.CleanupPolicy.Paths, override.Path)
		}
	}

	setup.CleanupPolicy, err = supervisorRetentionPaths(ctx, setup.CleanupPolicy)
	if err != nil {
		return err
	}

	if err := metrics.prepareCleanup(ctx, false); err != nil {
		return err
	}

	result, cleanupError := slogger.RunCleanupOnceContext(ctx, setup.CleanupPolicy)
	changed := append([]string(nil), result.TrimmedPaths...)
	changed = append(changed, result.DeletedPaths...)
	processPath := slogger.DefaultProcessPath(cfg.Logging, slogger.ProcessRoleDaemon)
	if slices.Contains(changed, filepath.Clean(processPath)) ||
		slices.Contains(changed, metricsRollupPath()) {
		if err := metrics.prepareCleanup(ctx, true); err != nil {
			slog.WarnContext(ctx, "daemon.retention.metrics_reset_failed", "err", err)
			return fmt.Errorf("reset metrics coverage after retention: %w", err)
		}
	}

	if cleanupError != nil {
		slog.WarnContext(ctx, "daemon.retention.logs_failed", "err", cleanupError)
		return fmt.Errorf("retain daemon logs: %w", cleanupError)
	}

	return nil
}
