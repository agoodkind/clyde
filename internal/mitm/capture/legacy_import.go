package capture

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"
)

const (
	legacyImportPause         = 10 * time.Millisecond
	legacyEmptyTextColumn     = "''"
	legacyOrderingTextColumn  = "CAST(ordering AS TEXT)"
	legacyRequestsTable       = "requests"
	legacyDecodedBodiesTable  = "decoded_bodies"
	legacyToolEventsTable     = "decoded_tool_events"
	legacyImportMaxConns      = 1
	legacyImportReadOnlyQuery = "?mode=ro&_busy_timeout=5000"
)

var legacyImportBatchSize = 64

var legacyImportWait = waitForLegacyImportPause

var legacyDatabaseFileSuffixes = []string{"-wal", "-shm", "-journal", ""}

var errLegacyImportMismatch = errors.New("capture: legacy import row count mismatch")

//go:embed sql/legacy_import_columns.sql
var legacyImportColumnsSQL string

//go:embed sql/legacy_import_max_request_id.sql
var legacyImportMaxRequestIDSQL string

//go:embed sql/legacy_import_count_requests.sql
var legacyImportCountRequestsSQL string

//go:embed sql/legacy_import_requests.sql
var legacyImportRequestsSQL string

//go:embed sql/legacy_import_tool_events.sql
var legacyImportToolEventsSQL string

//go:embed sql/legacy_import_read_progress.sql
var legacyImportReadProgressSQL string

//go:embed sql/legacy_import_save_progress.sql
var legacyImportSaveProgressSQL string

type legacyImportStop string

const (
	legacyImportStopExhausted legacyImportStop = "exhausted"
	legacyImportStopMaxAge    legacyImportStop = "max_age"
	legacyImportStopMaxBytes  legacyImportStop = "max_bytes"
	legacyImportStopPaused    legacyImportStop = "paused"
)

type legacyImportProgress struct {
	cursorRequestID sql.NullInt64
	maxRequestID    sql.NullInt64
	rowsImported    int64
	stopReason      legacyImportStop
	completed       bool
}

type legacyTables struct {
	hasRequests      bool
	hasDecodedBodies bool
	hasToolEvents    bool
	requestsQuery    string
	toolEventsQuery  string
}

type legacyRequest struct {
	id                 int64
	timestamp          int64
	client             string
	provider           string
	concern            string
	host               string
	method             string
	path               string
	status             int64
	requestID          string
	upstreamRequestID  string
	sessionID          string
	conversationID     string
	conversationSource string
	traceID            string
	requestHeaders     string
	responseHeaders    string
	requestType        string
	responseType       string
	requestBytes       int64
	responseBytes      int64
	durationMS         int64
}

type legacyImportRun struct {
	store      *Store
	legacy     *sql.DB
	tables     legacyTables
	progress   legacyImportProgress
	target     *sql.DB
	targetHour time.Time
	targetPath string
}

// RunLegacyImport copies legacy capture exchanges into hour files.
//
// RunLegacyImport copies the newest rows first, saves its progress in state.db
// after each batch, and deletes the legacy database after the copied row count
// matches the legacy row count.
//
//	err := store.RunLegacyImport(ctx)
func (s *Store) RunLegacyImport(ctx context.Context) error {
	legacyPath := s.cfg.LegacyDBPath
	skipReason, err := legacyCopySkipReason(ctx, legacyPath, s.log)
	if err != nil {
		return err
	}

	if skipReason == legacyCopySkipUnset || skipReason == legacyCopySkipMissing {
		return nil
	}

	if !s.WriterReady() {
		s.log.WarnContext(ctx, "mitm.capture.legacy_import_writer_not_ready")

		return ErrWriterNotReady
	}

	progress, err := s.readLegacyImportProgress(ctx)
	if err != nil {
		return err
	}

	if progress.completed {
		return nil
	}

	run, err := s.openLegacyImport(ctx, legacyPath, progress)
	if err != nil {
		return err
	}

	stop, err := run.importBatches(ctx)
	if err != nil {
		run.close(ctx)

		return err
	}

	if stop == legacyImportStopPaused {
		run.close(ctx)
		s.log.InfoContext(
			ctx,
			"mitm.capture.legacy_import_paused",
			"cursor_request_id",
			run.progress.cursorRequestID.Int64,
			"rows_imported",
			run.progress.rowsImported,
		)

		return nil
	}

	finishContext := context.WithoutCancel(ctx)
	legacyRows, err := run.countLegacyRows(finishContext)
	run.close(ctx)
	if err != nil {
		return err
	}

	return s.finishLegacyImport(finishContext, legacyPath, run.progress, stop, legacyRows)
}

func (r *legacyImportRun) interrupted(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	case <-r.store.done:
		return true
	default:
		return false
	}
}

func waitForLegacyImportPause(ctx context.Context, done <-chan struct{}) {
	timer := time.NewTimer(legacyImportPause)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-done:
	case <-timer.C:
	}
}

func (s *Store) openLegacyImport(
	ctx context.Context,
	legacyPath string,
	progress legacyImportProgress,
) (*legacyImportRun, error) {
	legacy, err := sql.Open("sqlite3", "file:"+legacyPath+legacyImportReadOnlyQuery)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_open_failed",
			"path",
			legacyPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("capture: open legacy capture %s: %w", legacyPath, err)
	}

	legacy.SetMaxOpenConns(legacyImportMaxConns)
	run := &legacyImportRun{
		store:  s,
		legacy: legacy,
		tables: legacyTables{
			hasRequests:      false,
			hasDecodedBodies: false,
			hasToolEvents:    false,
			requestsQuery:    "",
			toolEventsQuery:  "",
		},
		progress:   progress,
		target:     nil,
		targetHour: time.Time{},
		targetPath: "",
	}

	if err := run.inspectLegacyTables(ctx); err != nil {
		run.close(ctx)

		return nil, err
	}

	s.log.InfoContext(
		ctx,
		"mitm.capture.legacy_import_started",
		"path",
		legacyPath,
		"max_request_id",
		run.progress.maxRequestID.Int64,
		"cursor_request_id",
		progress.cursorRequestID.Int64,
		"rows_imported",
		progress.rowsImported,
	)

	return run, nil
}

func (r *legacyImportRun) inspectLegacyTables(ctx context.Context) error {
	requestColumns, err := r.tableColumns(ctx, legacyRequestsTable)
	if err != nil {
		return err
	}

	decodedBodyColumns, err := r.tableColumns(ctx, legacyDecodedBodiesTable)
	if err != nil {
		return err
	}

	toolEventColumns, err := r.tableColumns(ctx, legacyToolEventsTable)
	if err != nil {
		return err
	}

	requestsQuery := strings.NewReplacer(
		"{{conversation_id}}",
		legacyColumnOrDefault(requestColumns, "conversation_id", legacyEmptyTextColumn),
		"{{conversation_source}}",
		legacyColumnOrDefault(requestColumns, "conversation_source", legacyEmptyTextColumn),
	).Replace(
		legacyImportRequestsSQL,
	)
	toolEventsQuery := strings.NewReplacer(
		"{{ordering_text}}",
		legacyColumnOrDefault(toolEventColumns, "ordering_text", legacyOrderingTextColumn),
		"{{input_encoding}}",
		legacyColumnOrDefault(toolEventColumns, "input_encoding", legacyEmptyTextColumn),
	).Replace(
		legacyImportToolEventsSQL,
	)
	r.tables = legacyTables{
		hasRequests:      len(requestColumns) > 0,
		hasDecodedBodies: len(decodedBodyColumns) > 0,
		hasToolEvents:    len(toolEventColumns) > 0,
		requestsQuery:    requestsQuery,
		toolEventsQuery:  toolEventsQuery,
	}

	if !r.tables.hasRequests || r.progress.maxRequestID.Valid {
		return nil
	}

	if err := r.legacy.QueryRowContext(ctx, legacyImportMaxRequestIDSQL).Scan(
		&r.progress.maxRequestID,
	); err != nil {
		r.store.log.WarnContext(ctx, "mitm.capture.legacy_import_max_id_failed", "err", err)

		return fmt.Errorf("capture: read legacy max request id: %w", err)
	}

	return nil
}

func (r *legacyImportRun) tableColumns(ctx context.Context, table string) (map[string]bool, error) {
	rows, err := r.legacy.QueryContext(ctx, legacyImportColumnsSQL, table)
	if err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_inspect_failed",
			"table",
			table,
			"err",
			err,
		)

		return nil, fmt.Errorf("capture: inspect legacy %s columns: %w", table, err)
	}

	defer func() { _ = rows.Close() }()
	columns := map[string]bool{}

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			r.store.log.WarnContext(
				ctx,
				"mitm.capture.legacy_import_inspect_failed",
				"table",
				table,
				"err",
				err,
			)

			return nil, fmt.Errorf("capture: scan legacy %s column: %w", table, err)
		}

		columns[name] = true
	}

	if err := rows.Err(); err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_inspect_failed",
			"table",
			table,
			"err",
			err,
		)

		return nil, fmt.Errorf("capture: inspect legacy %s columns: %w", table, err)
	}

	return columns, nil
}

func legacyColumnOrDefault(columns map[string]bool, name string, fallback string) string {
	if columns[name] {
		return name
	}

	return fallback
}

func (r *legacyImportRun) importBatches(ctx context.Context) (legacyImportStop, error) {
	if !r.tables.hasRequests {
		return legacyImportStopExhausted, nil
	}

	for {
		if r.interrupted(ctx) {
			return legacyImportStopPaused, nil
		}

		overLimit, err := r.overSizeLimit()
		if err != nil {
			return "", err
		}

		if overLimit {
			return legacyImportStopMaxBytes, nil
		}

		batchContext := context.WithoutCancel(ctx)
		requests, err := r.readRequestBatch(batchContext)
		if err != nil {
			return "", err
		}

		if len(requests) == 0 {
			return legacyImportStopExhausted, nil
		}

		retained := r.retainedRequests(requests)
		if len(retained) > 0 {
			if err := r.importBatch(batchContext, retained); err != nil {
				return "", err
			}
		}

		if len(retained) < len(requests) {
			return legacyImportStopMaxAge, nil
		}

		legacyImportWait(ctx, r.store.done)
	}
}

func (r *legacyImportRun) overSizeLimit() (bool, error) {
	maxBytes := r.store.cfg.RetentionMaxBytes
	if maxBytes <= 0 {
		return false, nil
	}

	total, err := captureFilesBytes(r.store.cfg.Dir, r.store.log)
	if err != nil {
		return false, err
	}

	return total > maxBytes, nil
}

func (r *legacyImportRun) retainedRequests(requests []legacyRequest) []legacyRequest {
	maxAge := r.store.cfg.RetentionMaxAge
	if maxAge <= 0 {
		return requests
	}

	cutoff := r.store.cfg.Now().Add(-maxAge).UnixNano()

	for index, request := range requests {
		if request.timestamp < cutoff {
			return requests[:index]
		}
	}

	return requests
}

func (r *legacyImportRun) readRequestBatch(ctx context.Context) ([]legacyRequest, error) {
	upperBound := r.progress.maxRequestID.Int64 + 1
	if r.progress.cursorRequestID.Valid {
		upperBound = r.progress.cursorRequestID.Int64
	}

	rows, err := r.legacy.QueryContext(
		ctx,
		r.tables.requestsQuery,
		upperBound,
		legacyImportBatchSize,
	)
	if err != nil {
		r.store.log.WarnContext(ctx, "mitm.capture.legacy_import_read_failed", "err", err)

		return nil, fmt.Errorf("capture: read legacy requests below %d: %w", upperBound, err)
	}

	defer func() { _ = rows.Close() }()
	requests := make([]legacyRequest, 0, legacyImportBatchSize)

	for rows.Next() {
		var request legacyRequest
		if err := rows.Scan(
			&request.id,
			&request.timestamp,
			&request.client,
			&request.provider,
			&request.concern,
			&request.host,
			&request.method,
			&request.path,
			&request.status,
			&request.requestID,
			&request.upstreamRequestID,
			&request.sessionID,
			&request.conversationID,
			&request.conversationSource,
			&request.traceID,
			&request.requestHeaders,
			&request.responseHeaders,
			&request.requestType,
			&request.responseType,
			&request.requestBytes,
			&request.responseBytes,
			&request.durationMS,
		); err != nil {
			r.store.log.WarnContext(ctx, "mitm.capture.legacy_import_read_failed", "err", err)

			return nil, fmt.Errorf("capture: scan legacy request: %w", err)
		}

		requests = append(requests, request)
	}

	if err := rows.Err(); err != nil {
		r.store.log.WarnContext(ctx, "mitm.capture.legacy_import_read_failed", "err", err)

		return nil, fmt.Errorf("capture: read legacy requests below %d: %w", upperBound, err)
	}

	return requests, nil
}

func legacyRequestHour(request legacyRequest) time.Time {
	return time.Unix(0, request.timestamp).UTC().Truncate(time.Hour)
}

func (r *legacyImportRun) importBatch(ctx context.Context, requests []legacyRequest) error {
	var imported int64

	start := 0
	for start < len(requests) {
		hour := legacyRequestHour(requests[start])

		end := start + 1
		for end < len(requests) && legacyRequestHour(requests[end]).Equal(hour) {
			end++
		}

		present, err := r.importHour(ctx, hour, requests[start:end])
		if err != nil {
			return err
		}

		imported += present
		start = end
	}

	lowestID := requests[len(requests)-1].id
	r.progress.cursorRequestID = sql.NullInt64{Int64: lowestID, Valid: true}
	r.progress.rowsImported += imported
	if err := r.store.saveLegacyImportProgress(ctx, r.progress); err != nil {
		return err
	}

	r.store.log.DebugContext(
		ctx,
		"mitm.capture.legacy_import_batch",
		"count",
		len(requests),
		"imported",
		imported,
		"cursor_request_id",
		lowestID,
		"rows_imported",
		r.progress.rowsImported,
	)

	return nil
}

func (r *legacyImportRun) importHour(
	ctx context.Context,
	hour time.Time,
	requests []legacyRequest,
) (int64, error) {
	target, err := r.targetDatabase(ctx, hour)
	if err != nil {
		return 0, err
	}

	transaction, err := target.BeginTx(ctx, nil)
	if err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_tx_begin_failed",
			"path",
			r.targetPath,
			"err",
			err,
		)

		return 0, fmt.Errorf("capture: begin legacy import into %s: %w", r.targetPath, err)
	}

	defer func() { _ = transaction.Rollback() }()
	var present int64

	for _, request := range requests {
		found, err := r.importRequest(ctx, transaction, request)
		if err != nil {
			return 0, err
		}

		if found {
			present++
		}
	}

	if err := transaction.Commit(); err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_commit_failed",
			"path",
			r.targetPath,
			"err",
			err,
		)

		return 0, fmt.Errorf("capture: commit legacy import into %s: %w", r.targetPath, err)
	}

	return present, nil
}

func (r *legacyImportRun) targetDatabase(ctx context.Context, hour time.Time) (*sql.DB, error) {
	if r.target != nil && r.targetHour.Equal(hour) {
		return r.target, nil
	}

	r.closeTarget(ctx)
	database, path, err := r.store.openSegment(ctx, hour, &openTimings{steps: nil})
	if err != nil {
		return nil, err
	}

	r.target = database
	r.targetHour = hour
	r.targetPath = path

	return database, nil
}

func (r *legacyImportRun) countLegacyRows(ctx context.Context) (int64, error) {
	if !r.progress.cursorRequestID.Valid {
		return 0, nil
	}

	var count int64
	if err := r.legacy.QueryRowContext(
		ctx,
		legacyImportCountRequestsSQL,
		r.progress.cursorRequestID.Int64,
		r.progress.maxRequestID.Int64,
	).Scan(
		&count,
	); err != nil {
		r.store.log.WarnContext(ctx, "mitm.capture.legacy_import_count_failed", "err", err)

		return 0, fmt.Errorf("capture: count legacy requests: %w", err)
	}

	return count, nil
}

func (r *legacyImportRun) closeTarget(ctx context.Context) {
	if r.target == nil {
		return
	}

	if err := r.target.Close(); err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_close_failed",
			"path",
			r.targetPath,
			"err",
			err,
		)
	}

	r.target = nil
	r.targetPath = ""
}

func (r *legacyImportRun) close(ctx context.Context) {
	r.closeTarget(ctx)
	if err := r.legacy.Close(); err != nil {
		r.store.log.WarnContext(ctx, "mitm.capture.legacy_import_close_failed", "err", err)
	}
}

func (s *Store) finishLegacyImport(
	ctx context.Context,
	legacyPath string,
	progress legacyImportProgress,
	stop legacyImportStop,
	legacyRows int64,
) error {
	progress.stopReason = stop
	if progress.rowsImported != legacyRows {
		if err := s.saveLegacyImportProgress(ctx, progress); err != nil {
			return err
		}

		s.log.ErrorContext(
			ctx,
			"mitm.capture.legacy_import_mismatch",
			"path",
			legacyPath,
			"rows_imported",
			progress.rowsImported,
			"legacy_rows",
			legacyRows,
			"stop_reason",
			string(stop),
			"err",
			errLegacyImportMismatch,
		)

		return nil
	}

	if err := s.deleteLegacyDatabase(ctx, legacyPath); err != nil {
		return err
	}

	progress.completed = true
	if err := s.saveLegacyImportProgress(ctx, progress); err != nil {
		return err
	}

	s.log.InfoContext(
		ctx,
		"mitm.capture.legacy_import_completed",
		"path",
		legacyPath,
		"rows_imported",
		progress.rowsImported,
		"legacy_rows",
		legacyRows,
		"stop_reason",
		string(stop),
	)

	return nil
}

func (s *Store) deleteLegacyDatabase(ctx context.Context, legacyPath string) error {
	for _, suffix := range legacyDatabaseFileSuffixes {
		path := legacyPath + suffix
		err := os.Remove(path)
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			continue
		}

		s.log.WarnContext(ctx, "mitm.capture.legacy_import_delete_failed", "path", path, "err", err)

		return fmt.Errorf("capture: delete legacy capture %s: %w", path, err)
	}

	return nil
}

func (s *Store) readLegacyImportProgress(ctx context.Context) (legacyImportProgress, error) {
	progress := legacyImportProgress{
		cursorRequestID: sql.NullInt64{Int64: 0, Valid: false},
		maxRequestID:    sql.NullInt64{Int64: 0, Valid: false},
		rowsImported:    0,
		stopReason:      "",
		completed:       false,
	}

	var stopReason string
	var completed int64
	err := s.stateDB.QueryRowContext(ctx, legacyImportReadProgressSQL).Scan(
		&progress.cursorRequestID,
		&progress.maxRequestID,
		&progress.rowsImported,
		&stopReason,
		&completed,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return progress, nil
	}

	if err != nil {
		s.log.WarnContext(ctx, "mitm.capture.legacy_import_progress_read_failed", "err", err)

		return progress, fmt.Errorf("capture: read legacy import progress: %w", err)
	}

	progress.stopReason = legacyImportStop(stopReason)
	progress.completed = completed == 1

	return progress, nil
}

func (s *Store) saveLegacyImportProgress(ctx context.Context, progress legacyImportProgress) error {
	if _, err := s.stateDB.ExecContext(
		ctx,
		legacyImportSaveProgressSQL,
		progress.cursorRequestID,
		progress.maxRequestID,
		progress.rowsImported,
		string(progress.stopReason),
		boolToInt(progress.completed),
	); err != nil {
		s.log.WarnContext(ctx, "mitm.capture.legacy_import_progress_save_failed", "err", err)

		return fmt.Errorf("capture: save legacy import progress: %w", err)
	}

	return nil
}
