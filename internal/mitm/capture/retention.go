package capture

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"goodkind.io/clyde/internal/clock"
)

const (
	retentionPendingDelay   = 10 * time.Millisecond
	retentionReportInterval = time.Hour
)

var errHourFileDelete = errors.New("capture: delete hour file")

// RunRetention performs bounded maintenance until ctx or Close stops it.
// The caller owns the worker and must join it before closing the store.
func (s *Store) RunRetention(ctx context.Context) {
	if !s.WriterReady() {
		s.log.WarnContext(ctx, "mitm.capture.retention_writer_not_ready")
		return
	}

	for {
		pending := s.prune(ctx)
		delay := s.cfg.RetentionInterval
		if pending {
			delay = retentionPendingDelay
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.done:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Store) prune(ctx context.Context) bool {
	err := s.pruneHourFiles(ctx)
	if err != nil && ctx.Err() == nil && !errors.Is(err, errHourFileDelete) {
		s.log.WarnContext(ctx, "mitm.capture.retention_failed", "err", err)
	}

	stateDeleted, err := s.deleteExpiredDriftChecks(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "mitm.capture.state_retention_failed", "err", err)
		}

		return false
	}

	return stateDeleted > 0
}

func (s *Store) pruneHourFiles(ctx context.Context) error {
	s.segmentMu.RLock()
	defer s.segmentMu.RUnlock()

	openHour := s.segmentHour
	openPath := s.segmentPath
	if openPath == "" {
		return nil
	}

	pass := s.newRetentionPass()
	if s.settled.covers(pass, s.cfg.Now()) {
		return nil
	}

	s.settled = unsettledPass()

	files, err := listHourFiles(s.cfg.Dir, s.log)
	if err != nil {
		return err
	}

	candidates := make([]hourFile, 0, len(files))
	for _, file := range files {
		if file.Hour.Before(openHour) {
			candidates = append(candidates, file)
		}
	}

	candidates, err = s.deleteExpiredHourFiles(ctx, candidates)
	if err != nil {
		return err
	}

	pass.nextExpiry = s.nextHourFileExpiry(candidates)
	if s.cfg.RetentionMaxBytes <= 0 {
		s.settled = pass

		return nil
	}

	total, err := captureFilesBytes(s.cfg.Dir, s.log)
	if err != nil {
		return err
	}

	for _, file := range candidates {
		if total <= s.cfg.RetentionMaxBytes {
			break
		}

		deletedBytes, err := s.deleteHourFile(ctx, file, "max_bytes")
		if err != nil {
			return err
		}

		total -= deletedBytes
	}

	if total > s.cfg.RetentionMaxBytes {
		s.reportCurrentFileOverLimit(ctx, openPath, total)

		return nil
	}

	s.settled = pass

	return nil
}

func (s *Store) deleteExpiredHourFiles(
	ctx context.Context,
	candidates []hourFile,
) ([]hourFile, error) {
	if s.cfg.RetentionMaxAge <= 0 {
		return candidates, nil
	}

	cutoff := s.cfg.Now().Add(-s.cfg.RetentionMaxAge)

	remaining := make([]hourFile, 0, len(candidates))
	for _, file := range candidates {
		hourEnd := file.Hour.Add(time.Hour)
		if !hourEnd.Before(cutoff) {
			remaining = append(remaining, file)

			continue
		}

		if _, err := s.deleteHourFile(ctx, file, "max_age"); err != nil {
			return nil, err
		}
	}

	return remaining, nil
}

func (s *Store) deleteHourFile(ctx context.Context, file hourFile, reason string) (int64, error) {
	size, err := databaseFilesBytes(file.Path, s.log)
	if err != nil {
		return 0, err
	}

	failedPath, err := removeDatabaseFiles(ctx, file.Path, databaseFileSuffixes, s.log)
	if err != nil {
		if s.deleteFailureReportDue(failedPath) {
			s.log.WarnContext(
				ctx,
				"mitm.capture.retention_delete_failed",
				"path",
				failedPath,
				"err",
				err,
			)
		}

		return 0, fmt.Errorf("%w %s: %w", errHourFileDelete, failedPath, err)
	}

	for _, suffix := range databaseFileSuffixes {
		delete(s.deleteFailureReports, file.Path+suffix)
	}

	s.log.InfoContext(
		ctx,
		"mitm.capture.retention_deleted_hour_file",
		"path",
		file.Path,
		"reason",
		reason,
		"bytes",
		size,
	)

	return size, nil
}

func (s *Store) reportCurrentFileOverLimit(ctx context.Context, openPath string, total int64) {
	now := s.cfg.Now()
	if !retentionReportDue(s.lastOverLimitReport, now) {
		return
	}

	s.lastOverLimitReport = now
	s.log.WarnContext(
		ctx,
		"mitm.capture.retention_current_file_over_limit",
		"path",
		openPath,
		"total_bytes",
		total,
		"max_bytes",
		s.cfg.RetentionMaxBytes,
	)
}

func (s *Store) deleteFailureReportDue(path string) bool {
	now := s.cfg.Now()
	if !retentionReportDue(s.deleteFailureReports[path], now) {
		return false
	}

	s.deleteFailureReports[path] = now

	return true
}

func retentionReportDue(lastReport time.Time, now time.Time) bool {
	return lastReport.IsZero() || now.Sub(lastReport) >= retentionReportInterval
}

func captureFilesBytes(dir string, log *slog.Logger) (int64, error) {
	files, err := listHourFiles(dir, log)
	if err != nil {
		return 0, err
	}

	total, err := databaseFilesBytes(StatePath(dir), log)
	if err != nil {
		return 0, err
	}

	for _, file := range files {
		size, err := databaseFilesBytes(file.Path, log)
		if err != nil {
			return 0, err
		}

		total += size
	}

	return total, nil
}

func databaseFilesBytes(path string, log *slog.Logger) (int64, error) {
	var total int64

	for _, suffix := range databaseFileSuffixes {
		info, err := os.Stat(path + suffix)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			log.Warn("mitm.capture.retention_stat_failed", "path", path+suffix, "err", err)

			return 0, fmt.Errorf("capture: stat %s: %w", path+suffix, err)
		}

		total += info.Size()
	}

	return total, nil
}

func (s *Store) deleteExpiredDriftChecks(ctx context.Context) (int64, error) {
	if s.cfg.RetentionMaxAge <= 0 {
		return 0, nil
	}

	const (
		initial      = false
		cutoffTime   = int64(0)
		sizeExceeded = false
	)

	oldestBefore := clock.Now().Add(-s.cfg.RetentionMaxAge).UnixNano()
	query := strings.NewReplacer("{{table}}", "drift_checks", "{{column}}", "ts").Replace(
		retentionHistorySQL,
	)
	result, err := s.stateDB.ExecContext(
		ctx,
		query,
		initial,
		cutoffTime,
		initial,
		sizeExceeded,
		oldestBefore,
		oldestBefore,
		sizeExceeded,
		initial,
	)
	if err != nil {
		s.log.WarnContext(ctx, "mitm.capture.retention_operation_failed", "err", err)

		return 0, fmt.Errorf("delete expired drift checks: %w", err)
	}

	deleted, err := result.RowsAffected()
	if err != nil {
		s.log.WarnContext(ctx, "mitm.capture.retention_operation_failed", "err", err)

		return 0, fmt.Errorf("count expired drift checks: %w", err)
	}

	if deleted > 0 {
		s.noteWrite()
	}

	return deleted, nil
}
