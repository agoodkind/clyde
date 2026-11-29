package daemon

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/conversation/vectorsearch"
)

func (run repairTimestampsRun) saveProgress(
	base timestampRepairProgress,
	cursor string,
	runReport vectorsearch.TimestampRepairReport,
	failed []string,
	complete bool,
) error {
	if run.options.DryRun || strings.TrimSpace(run.options.ConversationID) != "" {
		return nil
	}

	next := base
	next.Cursor = cursor
	next.Complete = complete
	next.UpdatedAt = clock.Now().UTC()
	next.Totals.Add(runReport)
	next.Failed = append(slices.Clone(base.Failed), failed...)
	next.LastRunRows = runReport.RowsWritten

	return writeTimestampRepairProgress(run.options.ProgressPath, next)
}

func readTimestampRepairProgress(path string) (timestampRepairProgress, error) {
	var progress timestampRepairProgress
	data, err := os.ReadFile(path)
	if err != nil {
		slog.Warn(
			"cli.daemon.repair_timestamps.progress_read_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"path",
			path,
			"err",
			err,
		)

		return progress, fmt.Errorf(
			"timestamp repair cannot resume without reading the progress file %s: %w",
			path,
			err,
		)
	}

	if err := json.Unmarshal(data, &progress); err != nil {
		slog.Warn(
			"cli.daemon.repair_timestamps.progress_decode_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"path",
			path,
			"err",
			err,
		)

		return progress, fmt.Errorf(
			"timestamp repair could not parse the progress file %s: %w",
			path,
			err,
		)
	}

	return progress, nil
}

func writeTimestampRepairProgress(path string, progress timestampRepairProgress) error {
	replaceFile := func() error {
		if err := os.MkdirAll(filepath.Dir(path), repairTimestampsProgressDirMode); err != nil {
			return fmt.Errorf("timestamp repair could not create the progress directory: %w", err)
		}

		data, err := json.MarshalIndent(progress, "", "  ")
		if err != nil {
			return fmt.Errorf("timestamp repair could not encode its progress: %w", err)
		}

		temporary, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
		if err != nil {
			return fmt.Errorf(
				"timestamp repair could not create a temporary progress file: %w",
				err,
			)
		}

		temporaryPath := temporary.Name()
		if _, err := temporary.Write(append(data, '\n')); err != nil {
			_ = temporary.Close()
			_ = os.Remove(temporaryPath)

			return fmt.Errorf(
				"timestamp repair could not write the temporary progress file: %w",
				err,
			)
		}

		if err := temporary.Chmod(repairTimestampsProgressFileMode); err != nil {
			_ = temporary.Close()
			_ = os.Remove(temporaryPath)

			return fmt.Errorf(
				"timestamp repair could not set permissions on the temporary progress file: %w",
				err,
			)
		}

		if err := temporary.Sync(); err != nil {
			_ = temporary.Close()
			_ = os.Remove(temporaryPath)

			return fmt.Errorf(
				"timestamp repair could not sync the temporary progress file: %w",
				err,
			)
		}

		if err := temporary.Close(); err != nil {
			_ = os.Remove(temporaryPath)

			return fmt.Errorf(
				"timestamp repair could not close the temporary progress file: %w",
				err,
			)
		}

		if err := os.Rename(temporaryPath, path); err != nil {
			_ = os.Remove(temporaryPath)

			return fmt.Errorf("timestamp repair could not replace the progress file: %w", err)
		}

		return nil
	}

	err := replaceFile()
	if err != nil {
		slog.Error(
			"cli.daemon.repair_timestamps.progress_write_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"path",
			path,
			"err",
			err,
		)

		return fmt.Errorf("%w (progress file %s)", err, path)
	}

	slog.Debug(
		"cli.daemon.repair_timestamps.progress_written",
		"concern",
		"cli.daemon",
		"component",
		"cli",
		"path",
		path,
		"cursor",
		progress.Cursor,
	)

	return nil
}
