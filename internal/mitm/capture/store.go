// Package capture stores request and response exchanges in local SQLite files.
// The daemon uses one file per UTC hour. A one-off listener uses one file for
// its entire run. A separate table stores the bodies for each request.
// SQL queries can join exchanges by request_id or trace_id.
//
// The store is single-writer by construction: callers hand records to
// [Store.Record], which enqueues them onto a buffered channel drained by one
// writer goroutine. Capture is best-effort diagnostics, so a full queue drops
// the record with a warning rather than blocking the proxy's hot path. A
// background goroutine deletes hour files past the configured age and
// total-size caps.
package capture

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	sq "github.com/Masterminds/squirrel"
	_ "github.com/mattn/go-sqlite3" // database/sql driver "sqlite3"

	"goodkind.io/clyde/internal/clock"
)

// DefaultMaxBodyBytes is the default per-body storage cap (8 MiB). Callers
// outside the package (the proxy's response buffer) read it so their in-memory
// buffer limit matches what the store will persist.
const DefaultMaxBodyBytes = 8 * 1024 * 1024

// ErrWriterNotReady reports a synchronous write before StartWriter ran.
var ErrWriterNotReady = errors.New("capture writer not started")

// ErrStoreClosed reports a writer start after Close.
var ErrStoreClosed = errors.New("capture store closed")

var errDirRequired = errors.New("capture: Dir is required")

const (
	defaultRetentionMaxAge   = 7 * 24 * time.Hour
	defaultRetentionMaxBytes = int64(5_000_000_000)
	defaultRetentionInterval = time.Second
	defaultQueueDepth        = 256
	// defaultSaveDelay lets one transaction write a changed page once for several
	// records. A crash can lose the records of this time.
	defaultSaveDelay = time.Second
	// maximumBatchBytes limits the memory of the records that wait.
	maximumBatchBytes = 16 * 1024 * 1024
	dbFileMode        = os.FileMode(0o600)
	// readPoolMaxConns bounds the read-only handle's connection pool so
	// per-request baseline reads cannot open an unbounded number of SQLite
	// connections. WAL allows several concurrent readers, so a small fixed
	// pool is enough.
	readPoolMaxConns = 4
)

// BodySide names which half of an exchange a body row holds.
type BodySide string

const (
	// BodyRequest marks the captured request body.
	BodyRequest BodySide = "request"
	// BodyResponse marks the captured response body.
	BodyResponse BodySide = "response"
)

// Config controls the SQLite capture store. Unresolved zero values use defaults.
type Config struct {
	// RecordingDisabled stops exchange writes without disabling baseline storage.
	RecordingDisabled bool
	// RedactionDisabled preserves adapter bodies in local captures.
	// The adapter still strips credential headers.
	RedactionDisabled bool
	// RecordingUntil stops exchange writes at this deadline. A zero deadline
	// leaves direct store callers unrestricted unless RecordingDisabled is true.
	RecordingUntil time.Time
	// RetentionResolved preserves explicit zero age or size limits after config loading.
	RetentionResolved bool
	// Dir is the required capture directory where StartWriter creates state.db and
	// the capture folder of hour files.
	Dir string
	// Now returns the time that selects the hour file for each exchange, and Config
	// uses clock.Now when Now is nil.
	Now func() time.Time
	// LegacyDBPath is the capture database that StartWriter copies state rows from
	// into a new state.db.
	LegacyDBPath string
	// MaxBodyBytes caps how many bytes of each body are stored. Bodies past
	// the cap are truncated and flagged; the full byte count is still recorded
	// on the request row. Defaults to 8 MiB.
	MaxBodyBytes int
	// RetentionMaxAge deletes an hour file after its hour ends more than this
	// duration ago. Defaults to 7 days.
	RetentionMaxAge time.Duration
	// RetentionMaxBytes deletes the oldest hour files while the hour files,
	// state.db, and their WAL and SHM files exceed this combined size. Defaults
	// to 5,000,000,000 bytes.
	RetentionMaxBytes int64
	// RetentionInterval is the prune cadence. Defaults to one second.
	RetentionInterval time.Duration
	// QueueDepth bounds the in-flight record channel. Defaults to 256.
	QueueDepth int
}

func (c Config) withDefaults() Config {
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = DefaultMaxBodyBytes
	}

	if !c.RetentionResolved && c.RetentionMaxAge == 0 {
		c.RetentionMaxAge = defaultRetentionMaxAge
	}

	if !c.RetentionResolved && c.RetentionMaxBytes == 0 {
		c.RetentionMaxBytes = defaultRetentionMaxBytes
	}

	if !c.RetentionResolved && c.RetentionInterval == 0 {
		c.RetentionInterval = defaultRetentionInterval
	}

	if c.QueueDepth <= 0 {
		c.QueueDepth = defaultQueueDepth
	}

	if c.Now == nil {
		c.Now = clock.Now
	}

	return c
}

// Record is one captured request/response exchange. Headers are typed
// [http.Header] values serialized to JSON at write time; bodies are the raw
// (decoded) bytes the proxy observed.
type Record struct {
	Timestamp         time.Time
	Client            string
	Provider          string
	Concern           string
	Host              string
	Method            string
	Path              string
	Status            int
	RequestID         string
	UpstreamRequestID string
	SessionID         string
	// ConversationID is the clyde-derived conversation id in "provider:native"
	// form persisted with the row, so a captured exchange joins to the
	// conversation that issued it. Empty when nothing resolved.
	ConversationID string
	// ConversationSource records how ConversationID was recovered. Empty
	// whenever ConversationID is empty.
	ConversationSource string
	TraceID            string
	RequestHeaders     http.Header
	ResponseHeaders    http.Header
	RequestBody        []byte
	ResponseBody       []byte
	RequestType        string
	ResponseType       string
	DecodedRequest     *DecodedBody
	Duration           time.Duration
}

// DecodeStatus identifies whether a provider-specific body decoder understood
// the captured transport bytes. The raw body remains the authoritative record.
type DecodeStatus string

const (
	// DecodeStatusSuccess indicates the provider decoder understood the body.
	DecodeStatusSuccess DecodeStatus = "success"
	// DecodeStatusFailed indicates the provider decoder retained an error.
	DecodeStatusFailed DecodeStatus = "failed"
)

// ToolEvent is one semantic tool event recovered from a decoded provider body.
type ToolEvent struct {
	Ordering            uint64
	CallID              string
	ToolName            string
	InputRepresentation string
	InputEncoding       ToolInputEncoding
}

// ToolInputEncoding identifies how InputRepresentation stores recovered tool
// input bytes.
type ToolInputEncoding string

const (
	// ToolInputEncodingJSON stores valid JSON text unchanged.
	ToolInputEncodingJSON ToolInputEncoding = "json"
	// ToolInputEncodingBase64 stores non-JSON tool input as standard base64.
	ToolInputEncodingBase64 ToolInputEncoding = "base64"
)

// DecodedBody is a durable provider-specific representation linked to a raw
// capture body. RepresentationJSON must preserve the decoder's field tree.
type DecodedBody struct {
	Format             string
	Status             DecodeStatus
	Error              string
	RepresentationJSON []byte
	ToolEvents         []ToolEvent
}

// Store is the SQLite-backed capture sink. Construct it with [Open] and release
// it with [Close]; it is safe to share across goroutines.
type Store struct {
	cfg Config
	log *slog.Logger
	db  *sql.DB
	// pieces is nil when the file of an earlier version has a bodies table.
	pieces               *pieceWriter
	saveDelay            time.Duration
	stateDB              *sql.DB
	stateRDB             *sql.DB
	legacyRDB            *sql.DB
	records              chan queuedRecord
	shapes               chan DriftShape
	checks               chan DriftCheck
	done                 chan struct{}
	closed               atomic.Bool
	writerReady          atomic.Bool
	writerMu             sync.Mutex
	segmentMu            sync.RWMutex
	segmentHour          time.Time
	segmentPath          string
	fixedPath            string
	committed            func(Summary)
	wg                   sync.WaitGroup
	lastOverLimitReport  time.Time
	deleteFailureReports map[string]time.Time
}

// Open opens the state and legacy state read-only pools and allocates the
// record queues.
func Open(ctx context.Context, cfg Config, log *slog.Logger) (*Store, error) {
	cfg = cfg.withDefaults()
	if cfg.RetentionMaxAge < 0 || cfg.RetentionMaxBytes < 0 || cfg.RetentionInterval <= 0 {
		return nil, fmt.Errorf(
			"capture: retention limits must be non-negative and interval must be positive",
		)
	}

	if cfg.RetentionMaxAge == 0 && cfg.RetentionMaxBytes == 0 {
		return nil, fmt.Errorf("capture: enable at least one retention limit")
	}

	if cfg.Dir == "" {
		return nil, errDirRequired
	}

	if log == nil {
		log = slog.Default()
	}

	statePath := StatePath(cfg.Dir)
	stateTimings := &openTimings{steps: nil}
	stateRDB, err := openReadHandle(ctx, statePath, "open_state_read_handle", log, stateTimings)
	if err != nil {
		return nil, err
	}

	stateTimings.log(ctx, log, statePath)
	legacyRDB, err := openLegacyReadHandle(ctx, cfg.LegacyDBPath, log)
	if err != nil {
		_ = stateRDB.Close()

		return nil, err
	}

	return newStore(cfg, log, stateRDB, legacyRDB), nil
}

// StartWriter opens the state writer, copies legacy state, and starts the
// capture writer.
func (s *Store) StartWriter(ctx context.Context) error {
	s.writerMu.Lock()
	defer s.writerMu.Unlock()

	if s.writerReady.Load() {
		return nil
	}

	if s.closed.Load() {
		s.log.WarnContext(ctx, "mitm.capture.start_writer_after_close")
		return ErrStoreClosed
	}

	stateDB, err := s.openStateDatabase(ctx)
	if err != nil {
		return err
	}

	timings := &openTimings{steps: nil}
	if err := s.openCaptureWriter(ctx, timings); err != nil {
		_ = stateDB.Close()
		return err
	}

	s.stateDB = stateDB
	timings.log(ctx, s.log, s.segmentPath)

	loopContext := context.WithoutCancel(ctx)
	s.wg.Add(1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.ErrorContext(
					loopContext,
					"mitm.capture.write_loop_panic",
					"err",
					fmt.Errorf("panic: %v", r),
				)
			}
		}()
		s.writeLoop(loopContext)
	}()

	s.writerReady.Store(true)

	return nil
}

// WriterReady reports whether StartWriter has started the write loop.
func (s *Store) WriterReady() bool {
	return s != nil && s.writerReady.Load()
}

func writerDSN(path string) string {
	dsnOptions := "?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate&_synchronous=NORMAL"
	return "file:" + path + dsnOptions
}

func readerDSN(path string) string {
	return "file:" + path + "?mode=ro&_busy_timeout=5000"
}

func openReadHandle(
	ctx context.Context,
	path string,
	stepName string,
	log *slog.Logger,
	timings *openTimings,
) (*sql.DB, error) {
	var rdb *sql.DB
	if err := timings.measure(
		stepName,
		func() error {
			var openErr error

			rdb, openErr = sql.Open("sqlite3", readerDSN(path))
			if openErr != nil {
				log.WarnContext(ctx, "mitm.capture.open_read_handle_failed", "err", openErr)

				return fmt.Errorf("capture: open read-only sqlite %s: %w", path, openErr)
			}

			return nil
		},
	); err != nil {
		return nil, err
	}

	rdb.SetMaxOpenConns(readPoolMaxConns)
	rdb.SetMaxIdleConns(readPoolMaxConns)

	return rdb, nil
}

func newStore(
	cfg Config,
	log *slog.Logger,
	stateRDB *sql.DB,
	legacyRDB *sql.DB,
) *Store {
	return &Store{
		cfg:                  cfg,
		log:                  log,
		db:                   nil,
		pieces:               nil,
		saveDelay:            defaultSaveDelay,
		stateDB:              nil,
		stateRDB:             stateRDB,
		legacyRDB:            legacyRDB,
		records:              make(chan queuedRecord, cfg.QueueDepth),
		shapes:               make(chan DriftShape, cfg.QueueDepth),
		checks:               make(chan DriftCheck, cfg.QueueDepth),
		done:                 make(chan struct{}),
		closed:               atomic.Bool{},
		writerReady:          atomic.Bool{},
		writerMu:             sync.Mutex{},
		segmentMu:            sync.RWMutex{},
		segmentHour:          time.Time{},
		segmentPath:          "",
		fixedPath:            "",
		committed:            nil,
		wg:                   sync.WaitGroup{},
		lastOverLimitReport:  time.Time{},
		deleteFailureReports: map[string]time.Time{},
	}
}

// schemaSQL is the capture store's DDL, kept in schema.sql so the schema is
// well-defined SQL rather than a Go string literal, and embedded at build time.
//
//go:embed schema.sql
var schemaSQL string

func ensureToolEventColumns(ctx context.Context, db *sql.DB, log *slog.Logger) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(decoded_tool_events)`)
	if err != nil {
		log.WarnContext(ctx, "mitm.capture.inspect_decoded_tool_event_columns_failed", "err", err)
		return fmt.Errorf("capture: inspect decoded tool event columns: %w", err)
	}

	defer func() { _ = rows.Close() }()
	hasInputEncoding := false
	hasOrderingText := false

	for rows.Next() {
		var columnID int
		var name string
		var columnType string
		var notNull int
		var defaultValue *string
		var primaryKey int
		if err := rows.Scan(
			&columnID,
			&name,
			&columnType,
			&notNull,
			&defaultValue,
			&primaryKey,
		); err != nil {
			log.WarnContext(ctx, "mitm.capture.scan_decoded_tool_event_column_failed", "err", err)
			return fmt.Errorf("capture: scan decoded tool event column: %w", err)
		}

		if name == "input_encoding" {
			hasInputEncoding = true
		}

		if name == "ordering_text" {
			hasOrderingText = true
		}
	}

	if err := rows.Err(); err != nil {
		log.WarnContext(ctx, "mitm.capture.inspect_decoded_tool_event_columns_failed", "err", err)
		return fmt.Errorf("capture: inspect decoded tool event columns: %w", err)
	}

	if !hasInputEncoding {
		if _, err := db.ExecContext(
			ctx,
			`ALTER TABLE decoded_tool_events ADD COLUMN input_encoding TEXT NOT NULL DEFAULT ''`,
		); err != nil {
			log.WarnContext(
				ctx,
				"mitm.capture.add_decoded_tool_input_encoding_column_failed",
				"err",
				err,
			)

			return fmt.Errorf("capture: add decoded tool input encoding column: %w", err)
		}
	}

	if !hasOrderingText {
		if _, err := db.ExecContext(
			ctx,
			`ALTER TABLE decoded_tool_events ADD COLUMN ordering_text TEXT NOT NULL DEFAULT ''`,
		); err != nil {
			log.WarnContext(
				ctx,
				"mitm.capture.add_decoded_tool_ordering_text_column_failed",
				"err",
				err,
			)

			return fmt.Errorf("capture: add decoded tool ordering text column: %w", err)
		}
	}

	if _, err := db.ExecContext(
		ctx,
		`UPDATE decoded_tool_events SET ordering_text=CAST(ordering AS TEXT) WHERE ordering_text=''`,
	); err != nil {
		log.WarnContext(ctx, "mitm.capture.backfill_decoded_tool_ordering_text_failed", "err", err)
		return fmt.Errorf("capture: backfill decoded tool ordering text: %w", err)
	}

	return nil
}

type addedRequestColumn struct {
	name      string
	statement string
}

var addedRequestColumns = []addedRequestColumn{
	{
		name:      "conversation_id",
		statement: `ALTER TABLE requests ADD COLUMN conversation_id TEXT NOT NULL DEFAULT ''`,
	},
	{
		name:      "conversation_source",
		statement: `ALTER TABLE requests ADD COLUMN conversation_source TEXT NOT NULL DEFAULT ''`,
	},
	{
		name:      "legacy_request_id",
		statement: `ALTER TABLE requests ADD COLUMN legacy_request_id INTEGER`,
	},
}

func ensureRequestsIdentityColumns(ctx context.Context, db *sql.DB, log *slog.Logger) error {
	var tableCount int
	if err := db.QueryRowContext(
		ctx,
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='requests'`,
	).Scan(
		&tableCount,
	); err != nil {
		log.WarnContext(ctx, "mitm.capture.inspect_requests_table_failed", "err", err)
		return fmt.Errorf("capture: inspect requests table: %w", err)
	}

	if tableCount == 0 {
		return nil
	}

	rows, err := db.QueryContext(ctx, `PRAGMA table_info(requests)`)
	if err != nil {
		log.WarnContext(ctx, "mitm.capture.inspect_requests_identity_columns_failed", "err", err)
		return fmt.Errorf("capture: inspect requests identity columns: %w", err)
	}

	defer func() { _ = rows.Close() }()
	existingColumns := map[string]bool{}

	for rows.Next() {
		var columnID int
		var name string
		var columnType string
		var notNull int
		var defaultValue *string
		var primaryKey int
		if err := rows.Scan(
			&columnID,
			&name,
			&columnType,
			&notNull,
			&defaultValue,
			&primaryKey,
		); err != nil {
			log.WarnContext(ctx, "mitm.capture.scan_requests_identity_column_failed", "err", err)
			return fmt.Errorf("capture: scan requests identity column: %w", err)
		}

		existingColumns[name] = true
	}

	if err := rows.Err(); err != nil {
		log.WarnContext(ctx, "mitm.capture.inspect_requests_identity_columns_failed", "err", err)
		return fmt.Errorf("capture: inspect requests identity columns: %w", err)
	}

	for _, column := range addedRequestColumns {
		if existingColumns[column.name] {
			continue
		}

		if _, err := db.ExecContext(ctx, column.statement); err != nil {
			log.WarnContext(
				ctx,
				"mitm.capture.add_requests_column_failed",
				"column",
				column.name,
				"err",
				err,
			)

			return fmt.Errorf("capture: add requests column %s: %w", column.name, err)
		}
	}

	return nil
}

// Record enqueues an exchange for asynchronous persistence. It never blocks: if
// the writer queue is full or the store is closed, the record is dropped with a
// warning, since capture is best-effort diagnostics and must not stall the
// proxy.
func (s *Store) Record(rec Record) {
	s.recordWithMetadata(rec, len(rec.RequestBody), len(rec.ResponseBody), false, false)
}

type queuedRecord struct {
	record            Record
	requestBytes      int
	responseBytes     int
	requestTruncated  bool
	responseTruncated bool
}

func (queued queuedRecord) storedBytes() int {
	return len(queued.record.RequestBody) + len(queued.record.ResponseBody)
}

func (s *Store) recordWithMetadata(
	rec Record,
	requestBytes int,
	responseBytes int,
	requestTruncated bool,
	responseTruncated bool,
) {
	if !s.RecordingEnabled() {
		return
	}

	queued := queuedRecord{
		record:            rec,
		requestBytes:      requestBytes,
		responseBytes:     responseBytes,
		requestTruncated:  requestTruncated,
		responseTruncated: responseTruncated,
	}
	select {
	case s.records <- queued:
	default:
		s.log.Warn(
			"mitm.capture.dropped",
			"reason",
			"queue_full",
			"host",
			rec.Host,
			"path",
			rec.Path,
		)
	}
}

func (s *Store) writeLoop(ctx context.Context) {
	defer s.wg.Done()

	for {
		select {
		case rec := <-s.records:
			s.insertWaiting(ctx, rec)
		case shape := <-s.shapes:
			s.insertShape(ctx, shape)
		case check := <-s.checks:
			s.insertCheck(ctx, check)
		case <-s.done:
			s.drain(ctx)
			return
		}
	}
}

func (s *Store) drain(ctx context.Context) {
	for {
		select {
		case rec := <-s.records:
			s.insertWaiting(ctx, rec)
		case shape := <-s.shapes:
			s.insertShape(ctx, shape)
		case check := <-s.checks:
			s.insertCheck(ctx, check)
		default:
			return
		}
	}
}

// insert writes records and their bodies in a single transaction on ctx. It is
// the store's sole write error boundary: it logs every failure, rolls back the
// transaction, and reports whether the commit succeeded.
func (s *Store) insert(ctx context.Context, batch []queuedRecord) bool {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.log.WarnContext(ctx, "mitm.capture.tx_begin_failed", "err", err)
		return false
	}

	rowIDs := make([]int64, 0, len(batch))

	for _, queued := range batch {
		rowID, ok := s.insertExchange(ctx, tx, queued)
		if !ok {
			_ = tx.Rollback()
			return false
		}

		rowIDs = append(rowIDs, rowID)
	}

	if err := tx.Commit(); err != nil {
		s.logExchangeFailure(ctx, "mitm.capture.commit_failed", batch[0].record, err)

		return false
	}

	if s.committed != nil {
		for index, queued := range batch {
			s.committed(queued.record.summary(rowIDs[index]))
		}
	}

	return true
}

func (s *Store) insertDecodedBody(
	ctx context.Context,
	tx *sql.Tx,
	rowID int64,
	which BodySide,
	decoded *DecodedBody,
) bool {
	if decoded == nil {
		return true
	}

	decodedSQL, decodedArgs, err := sq.Insert("decoded_bodies").
		Columns(
			"request_row_id",
			"which",
			"format",
			"status",
			"decode_error",
			"representation_json",
		).
		Values(
			rowID,
			string(which),
			decoded.Format,
			string(decoded.Status),
			decoded.Error,
			decoded.RepresentationJSON,
		).
		ToSql()
	if err != nil {
		s.log.WarnContext(
			ctx,
			"mitm.capture.build_decoded_body_insert_failed",
			"which",
			string(which),
			"err",
			err,
		)

		return false
	}

	result, err := tx.ExecContext(ctx, decodedSQL, decodedArgs...)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"mitm.capture.insert_decoded_body_failed",
			"which",
			string(which),
			"err",
			err,
		)

		return false
	}

	decodedBodyID, err := result.LastInsertId()
	if err != nil {
		s.log.WarnContext(
			ctx,
			"mitm.capture.decoded_body_last_insert_id_failed",
			"which",
			string(which),
			"err",
			err,
		)

		return false
	}

	for _, event := range decoded.ToolEvents {
		legacyOrdering := int64(0)
		if event.Ordering <= uint64(1<<63-1) {
			legacyOrdering = int64(event.Ordering)
		}

		orderingText := strconv.FormatUint(event.Ordering, 10)
		eventSQL, eventArgs, buildErr := sq.Insert("decoded_tool_events").
			Columns(
				"decoded_body_id",
				"ordering",
				"ordering_text",
				"call_id",
				"tool_name",
				"input_representation",
				"input_encoding",
			).
			Values(
				decodedBodyID,
				legacyOrdering,
				orderingText,
				event.CallID,
				event.ToolName,
				event.InputRepresentation,
				string(event.InputEncoding),
			).
			ToSql()
		if buildErr != nil {
			s.log.WarnContext(
				ctx,
				"mitm.capture.build_decoded_tool_event_insert_failed",
				"err",
				buildErr,
			)

			return false
		}

		if _, execErr := tx.ExecContext(ctx, eventSQL, eventArgs...); execErr != nil {
			s.log.WarnContext(ctx, "mitm.capture.insert_decoded_tool_event_failed", "err", execErr)
			return false
		}
	}

	return true
}

// insertBody writes one body row, returning false (after logging) on failure so
// the caller can roll back. An empty body is a no-op success.
func (s *Store) insertBody(
	ctx context.Context,
	tx *sql.Tx,
	rowID int64,
	which BodySide,
	contentType string,
	body []byte,
	alreadyTruncated bool,
) bool {
	if len(body) == 0 {
		return true
	}

	stored, truncated := s.capBody(body)
	truncated = truncated || alreadyTruncated
	isText := utf8.Valid(stored)

	if s.pieces != nil {
		return s.pieces.write(
			ctx,
			tx,
			bodyRow{
				requestRowID: rowID,
				which:        which,
				contentType:  contentType,
				isText:       isText,
				truncated:    truncated,
				data:         stored,
			},
		) == nil
	}

	bodySQL, bodyArgs, err := sq.Insert("bodies").
		Columns(
			"request_row_id",
			"which",
			"content_type",
			"is_text",
			"truncated",
			"data",
		).
		Values(
			rowID,
			string(which),
			contentType,
			boolToInt(isText),
			boolToInt(truncated),
			stored,
		).
		ToSql()
	if err != nil {
		s.log.WarnContext(
			ctx,
			"mitm.capture.build_body_insert_failed",
			"which",
			string(which),
			"err",
			err,
		)

		return false
	}

	if _, err := tx.ExecContext(ctx, bodySQL, bodyArgs...); err != nil {
		s.log.WarnContext(
			ctx,
			"mitm.capture.insert_body_failed",
			"which",
			string(which),
			"err",
			err,
		)

		return false
	}

	return true
}

func (s *Store) capBody(body []byte) (stored []byte, truncated bool) {
	if len(body) <= s.cfg.MaxBodyBytes {
		return body, false
	}

	return body[:s.cfg.MaxBodyBytes], true
}

// Close stops accepting records and closes the read pool. When the writer
// started, Close also drains the writer queue and checkpoints the WAL into the
// main database file on ctx. It satisfies a livetrack-style closer; reason is
// logged. Close is idempotent.
func (s *Store) Close(ctx context.Context, reason string) error {
	if s == nil {
		return nil
	}

	s.writerMu.Lock()
	defer s.writerMu.Unlock()

	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}

	close(s.done)
	s.wg.Wait()

	if s.db == nil {
		s.closeReadHandles(ctx, reason)
		s.log.WarnContext(
			ctx,
			"mitm.capture.closed_without_writer",
			"reason",
			reason,
			"dropped_records",
			len(s.records),
			"dropped_shapes",
			len(s.shapes),
			"dropped_checks",
			len(s.checks),
		)

		return nil
	}

	// Flush the WAL into the main database file so a freshly opened connection
	// (a query tool, or the daemon after reload) sees every committed row.
	// Without an explicit checkpoint the main file can stay zero-length while
	// all committed data sits in the -wal sidecar, which a new reader opening
	// the empty main file discards.
	for _, database := range []*sql.DB{s.db, s.stateDB} {
		if _, err := database.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			s.log.WarnContext(ctx, "mitm.capture.checkpoint_failed", "reason", reason, "err", err)
		}
	}

	s.closeReadHandles(ctx, reason)

	if err := errors.Join(s.db.Close(), s.stateDB.Close()); err != nil {
		s.log.WarnContext(ctx, "mitm.capture.close_failed", "reason", reason, "err", err)
		return fmt.Errorf("capture: close db: %w", err)
	}

	s.log.InfoContext(ctx, "mitm.capture.closed", "reason", reason)

	return nil
}

// insertWaiting writes a record and all records that already wait behind it. One
// transaction writes each changed page once for all of them.
func (s *Store) insertWaiting(ctx context.Context, first queuedRecord) {
	var batch []queuedRecord

	for _, queued := range s.waitingRecords(first) {
		if hour, changed := s.needsSegment(); changed {
			// The earlier records belong to the file of the previous hour.
			s.insertBatch(ctx, batch)
			batch = nil

			if !s.openNextSegment(ctx, queued.record, hour) {
				continue
			}
		}

		batch = append(batch, queued)
	}

	s.insertBatch(ctx, batch)
}

func (s *Store) insertBatch(ctx context.Context, batch []queuedRecord) {
	if len(batch) == 0 {
		return
	}

	committed := s.insert(ctx, batch)
	s.pieces.finish(committed)

	if committed || len(batch) == 1 {
		return
	}

	// One invalid record must not stop the others.
	for index := range batch {
		s.pieces.finish(s.insert(ctx, batch[index:index+1]))
	}
}

// waitingRecords collects the records that arrive during the save delay. It
// stops early at the size limits and when the store closes.
func (s *Store) waitingRecords(first queuedRecord) []queuedRecord {
	batch := []queuedRecord{first}
	size := first.storedBytes()

	timer := time.NewTimer(s.saveDelay)
	defer timer.Stop()

	waiting := s.saveDelay > 0

	for len(batch) < s.cfg.QueueDepth && size < maximumBatchBytes {
		var next queuedRecord

		if waiting {
			select {
			case next = <-s.records:
			case <-timer.C:
				waiting = false

				continue
			case <-s.done:
				waiting = false

				continue
			}
		} else {
			select {
			case next = <-s.records:
			default:
				return batch
			}
		}

		batch = append(batch, next)
		size += next.storedBytes()
	}

	return batch
}

func (s *Store) insertExchange(
	ctx context.Context,
	tx *sql.Tx,
	queued queuedRecord,
) (int64, bool) {
	rec := queued.record

	rowID, ok := s.insertRequestRow(ctx, tx, queued)
	if !ok {
		return 0, false
	}

	if !s.insertBody(
		ctx,
		tx,
		rowID,
		BodyRequest,
		rec.RequestType,
		rec.RequestBody,
		queued.requestTruncated,
	) {
		return 0, false
	}

	if !s.insertBody(
		ctx,
		tx,
		rowID,
		BodyResponse,
		rec.ResponseType,
		rec.ResponseBody,
		queued.responseTruncated,
	) {
		return 0, false
	}

	return rowID, s.insertDecodedBody(ctx, tx, rowID, BodyRequest, rec.DecodedRequest)
}

func (s *Store) insertRequestRow(
	ctx context.Context,
	tx *sql.Tx,
	queued queuedRecord,
) (int64, bool) {
	rec := queued.record
	requestSQL, requestArgs, err := sq.Insert("requests").
		Columns(
			"ts",
			"client",
			"provider",
			"concern",
			"host",
			"method",
			"path",
			"status",
			"request_id",
			"upstream_request_id",
			"session_id",
			"conversation_id",
			"conversation_source",
			"trace_id",
			"req_headers",
			"resp_headers",
			"req_content_type",
			"resp_content_type",
			"req_bytes",
			"resp_bytes",
			"duration_ms",
		).
		Values(
			rec.Timestamp.UnixNano(),
			rec.Client,
			rec.Provider,
			rec.Concern,
			rec.Host,
			rec.Method,
			rec.Path,
			rec.Status,
			rec.RequestID,
			rec.UpstreamRequestID,
			rec.SessionID,
			rec.ConversationID,
			rec.ConversationSource,
			rec.TraceID,
			encodeHeaders(rec.RequestHeaders),
			encodeHeaders(rec.ResponseHeaders),
			rec.RequestType,
			rec.ResponseType,
			queued.requestBytes,
			queued.responseBytes,
			rec.Duration.Milliseconds(),
		).
		ToSql()
	if err != nil {
		s.logExchangeFailure(ctx, "mitm.capture.build_request_insert_failed", rec, err)
		return 0, false
	}

	res, err := tx.ExecContext(ctx, requestSQL, requestArgs...)
	if err != nil {
		s.logExchangeFailure(ctx, "mitm.capture.insert_request_failed", rec, err)
		return 0, false
	}

	rowID, err := res.LastInsertId()
	if err != nil {
		s.logExchangeFailure(ctx, "mitm.capture.last_insert_id_failed", rec, err)
		return 0, false
	}

	return rowID, true
}

func (s *Store) logExchangeFailure(ctx context.Context, event string, rec Record, err error) {
	s.log.WarnContext(ctx, event, "host", rec.Host, "path", rec.Path, "err", err)
}

func (s *Store) closeReadHandles(ctx context.Context, reason string) {
	for _, handle := range []*sql.DB{s.stateRDB, s.legacyRDB} {
		if handle == nil {
			continue
		}

		if err := handle.Close(); err != nil {
			s.log.WarnContext(
				ctx,
				"mitm.capture.read_handle_close_failed",
				"reason",
				reason,
				"err",
				err,
			)
		}
	}
}

func (s *Store) openCaptureWriter(ctx context.Context, timings *openTimings) error {
	hour := s.currentHour()
	db, path, err := s.openSegment(ctx, hour, timings)
	if err != nil {
		return err
	}

	pieces, err := newPieceWriter(ctx, db)
	if err != nil {
		_ = db.Close()

		return err
	}

	s.segmentMu.Lock()
	previous, previousPath := s.swapSegment(db, pieces, hour, path)
	s.segmentMu.Unlock()

	s.releasePreviousSegment(ctx, previous, previousPath)

	return nil
}

func encodeHeaders(h http.Header) string {
	if len(h) == 0 {
		return ""
	}

	raw, err := json.Marshal(h)
	if err != nil {
		return ""
	}

	return string(raw)
}

func boolToInt(v bool) int {
	if v {
		return 1
	}

	return 0
}
