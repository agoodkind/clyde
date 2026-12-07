package capture

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"time"

	"goodkind.io/clyde/internal/clock"
)

const (
	captureSchemaVersion = 3
	slowOpenStepAfter    = time.Second
)

type openStep struct {
	name     string
	duration time.Duration
}

type openTimings struct {
	steps []openStep
}

func (t *openTimings) measure(name string, run func() error) error {
	started := clock.Now()
	err := run()
	t.steps = append(t.steps, openStep{name: name, duration: clock.Since(started)})

	return err
}

func (t *openTimings) log(ctx context.Context, log *slog.Logger, path string) {
	var total time.Duration
	var slowest openStep

	for _, step := range t.steps {
		total += step.duration
		if step.duration > slowest.duration {
			slowest = step
		}

		if step.duration > slowOpenStepAfter {
			log.WarnContext(
				ctx,
				"mitm.capture.open_step_slow",
				"step",
				step.name,
				"duration_ms",
				step.duration.Milliseconds(),
			)
		}
	}

	log.InfoContext(
		ctx,
		"mitm.capture.opened",
		"path",
		path,
		"total_ms",
		total.Milliseconds(),
		"slowest_step",
		slowest.name,
		"slowest_ms",
		slowest.duration.Milliseconds(),
	)
}

func autoVacuumOption(path string) string {
	info, err := os.Stat(path)
	if err == nil && info.Size() > 0 {
		return ""
	}

	return "&_auto_vacuum=incremental"
}

func readUserVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		slog.WarnContext(ctx, "mitm.capture.read_user_version_failed", "err", err)

		return 0, fmt.Errorf("capture: read user_version: %w", err)
	}

	return version, nil
}

func applyCaptureSchema(
	ctx context.Context,
	database *sql.DB,
	log *slog.Logger,
	timings *openTimings,
) error {
	var version int
	if err := timings.measure(
		"read_user_version",
		func() error {
			var readErr error
			version, readErr = readUserVersion(ctx, database)

			return readErr
		},
	); err != nil {
		return err
	}

	if version >= captureSchemaVersion {
		return nil
	}

	if err := timings.measure(
		"inspect_requests_table",
		func() error {
			return ensureRequestsIdentityColumns(ctx, database, log)
		},
	); err != nil {
		return err
	}

	if err := timings.measure(
		"apply_schema",
		func() error {
			if _, err := database.ExecContext(ctx, schemaSQL); err != nil {
				log.WarnContext(ctx, "mitm.capture.apply_schema_failed", "err", err)

				return fmt.Errorf("capture: apply schema: %w", err)
			}

			return nil
		},
	); err != nil {
		return err
	}

	if err := timings.measure(
		"ensure_tool_event_columns",
		func() error {
			return ensureToolEventColumns(ctx, database, log)
		},
	); err != nil {
		return err
	}

	_ = timings.measure(
		"initial_checkpoint",
		func() error {
			if _, err := database.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
				log.WarnContext(ctx, "mitm.capture.initial_checkpoint_failed", "err", err)
			}

			return nil
		},
	)

	if err := timings.measure(
		"write_hour_file_retention_state",
		func() error {
			if _, err := database.ExecContext(ctx, retentionHourFileStateSQL); err != nil {
				log.WarnContext(
					ctx,
					"mitm.capture.write_hour_file_retention_state_failed",
					"err",
					err,
				)

				return fmt.Errorf("capture: write hour file retention state: %w", err)
			}

			return nil
		},
	); err != nil {
		return err
	}

	return timings.measure(
		"write_user_version",
		func() error {
			pragma := fmt.Sprintf("PRAGMA user_version = %d", captureSchemaVersion)
			if _, err := database.ExecContext(ctx, pragma); err != nil {
				log.WarnContext(ctx, "mitm.capture.write_user_version_failed", "err", err)

				return fmt.Errorf("capture: write user_version: %w", err)
			}

			return nil
		},
	)
}
