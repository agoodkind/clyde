package conversation

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const cacheDirectoryMode = os.FileMode(0o755)

//go:embed sql/cache/schema.sql
var cacheSchemaSQL string

//go:embed sql/cache/read_records.sql
var readRecordsSQL string

//go:embed sql/cache/read_stamps.sql
var readStampsSQL string

//go:embed sql/cache/read_scan_states.sql
var readScanStatesSQL string

//go:embed sql/cache/read_refresh.sql
var readRefreshSQL string

//go:embed sql/cache/save_record.sql
var saveRecordSQL string

//go:embed sql/cache/save_stamp.sql
var saveStampSQL string

//go:embed sql/cache/save_scan_state.sql
var saveScanStateSQL string

//go:embed sql/cache/save_refresh.sql
var saveRefreshSQL string

//go:embed sql/cache/delete_record.sql
var deleteRecordSQL string

//go:embed sql/cache/delete_stamp.sql
var deleteStampSQL string

//go:embed sql/cache/delete_scan_state.sql
var deleteScanStateSQL string

var cacheSpec = databaseSpec{
	name:        "conversation cache",
	schema:      cacheSchemaSQL,
	version:     cacheFormatVersion,
	keepDamaged: false,
}

// cacheState is the content of the cache after one refresh.
type cacheState struct {
	records     []Record
	stamps      map[string]FileStamp
	multiStates map[string]MultiConversationScanState
	completedAt time.Time
	// revision identifies the transaction that wrote this state. Each write
	// stores a new value. It is empty for a state that is not in the database.
	revision string
}

func emptyCacheState() cacheState {
	return cacheState{
		records:     nil,
		stamps:      nil,
		multiStates: nil,
		completedAt: time.Time{},
		revision:    "",
	}
}

// recordRow is the key of a record. Two artifacts can produce one
// conversation ID. The occurrence keeps both records and their order.
type recordRow struct {
	conversationID string
	occurrence     int
}

func recordRows(records []Record) map[recordRow]Record {
	rows := make(map[recordRow]Record, len(records))
	occurrences := make(map[string]int, len(records))

	for _, record := range records {
		row := recordRow{conversationID: record.ID, occurrence: occurrences[record.ID]}
		occurrences[record.ID]++
		rows[row] = record
	}

	return rows
}

func compareRecordRows(left recordRow, right recordRow) int {
	return cmp.Or(
		cmp.Compare(left.conversationID, right.conversationID),
		cmp.Compare(left.occurrence, right.occurrence),
	)
}

// splitRecordKey reverses recordKey.
func splitRecordKey(key string) (string, string) {
	path, selector, _ := strings.Cut(key, recordKeySeparator)

	return path, selector
}

// readCacheRows returns the state in the database. The second result is false
// when the database does not exist.
func readCacheRows(ctx context.Context, path string) (cacheState, bool, error) {
	state := emptyCacheState()

	present, err := readDatabase(
		ctx,
		cacheSpec,
		path,
		func(ctx context.Context, transaction *sql.Tx) error {
			var readErr error
			state, readErr = readCacheState(ctx, transaction)

			return readErr
		},
	)
	if err != nil || !present {
		return emptyCacheState(), false, err
	}

	return state, true, nil
}

func readCacheState(ctx context.Context, transaction *sql.Tx) (cacheState, error) {
	state := cacheState{
		records:     nil,
		stamps:      make(map[string]FileStamp),
		multiStates: make(map[string]MultiConversationScanState),
		completedAt: time.Time{},
		revision:    "",
	}

	revision, completedAt, err := readRefresh(ctx, transaction)
	if err != nil {
		return state, err
	}

	state.revision = revision
	state.completedAt = completedAt

	if err := readRows(
		ctx,
		transaction,
		readRecordsSQL,
		func(rows *sql.Rows) error {
			var body []byte
			if err := rows.Scan(&body); err != nil {
				return databaseFailure("scan record", err)
			}

			record, err := decodeRow[Record](body)
			state.records = append(state.records, record)

			return err
		},
	); err != nil {
		return state, err
	}

	if err := readRows(
		ctx,
		transaction,
		readStampsSQL,
		func(rows *sql.Rows) error {
			var artifactPath, selector string
			var body []byte
			if err := rows.Scan(&artifactPath, &selector, &body); err != nil {
				return databaseFailure("scan stamp", err)
			}

			stamp, err := decodeRow[FileStamp](body)
			state.stamps[recordKey(artifactPath, selector)] = stamp

			return err
		},
	); err != nil {
		return state, err
	}

	if err := readRows(
		ctx,
		transaction,
		readScanStatesSQL,
		func(rows *sql.Rows) error {
			var artifactPath string
			var body []byte
			if err := rows.Scan(&artifactPath, &body); err != nil {
				return databaseFailure("scan progress", err)
			}

			scanState, err := decodeRow[MultiConversationScanState](body)
			state.multiStates[artifactPath] = scanState

			return err
		},
	); err != nil {
		return state, err
	}

	sortRecords(state.records)

	return state, nil
}

func readRefresh(ctx context.Context, transaction *sql.Tx) (string, time.Time, error) {
	var revision, completedText string

	err := transaction.QueryRowContext(ctx, readRefreshSQL).Scan(&revision, &completedText)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, nil
	}

	if err != nil {
		return "", time.Time{}, databaseFailure("read refresh", err)
	}

	completedAt, err := time.Parse(time.RFC3339Nano, completedText)
	if err != nil {
		return "", time.Time{}, invalidDatabase("parse completion time", err)
	}

	return revision, completedAt, nil
}

func readRows(
	ctx context.Context,
	transaction *sql.Tx,
	query string,
	read func(rows *sql.Rows) error,
) error {
	rows, err := transaction.QueryContext(ctx, query)
	if err != nil {
		return databaseFailure("query rows", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		if err := read(rows); err != nil {
			return err
		}
	}

	if err := rows.Err(); err != nil {
		return databaseFailure("read rows", err)
	}

	return nil
}

// cacheRow lists the values that the cache stores as JSON.
type cacheRow interface {
	Record | FileStamp | MultiConversationScanState
}

func decodeRow[Row cacheRow](body []byte) (Row, error) {
	var row Row
	if err := json.Unmarshal(body, &row); err != nil {
		return row, invalidDatabase("decode row", err)
	}

	return row, nil
}

// saveCache writes the state of a refresh and returns its revision.
func (idx *Index) saveCache(
	ctx context.Context,
	stored cacheState,
	refreshed cacheState,
) (string, error) {
	if err := os.MkdirAll(filepath.Dir(idx.cachePath), cacheDirectoryMode); err != nil {
		return "", logDatabaseFailure(ctx, cacheSpec, idx.cachePath, "create the folder of", err)
	}

	return writeCacheRows(ctx, &idx.cacheDatabase, idx.cachePath, stored, refreshed)
}

// writeCacheRows stores next and returns its revision. It writes only the
// rows that differ from base. If another process wrote after base, it compares
// next with the rows in the database instead.
func writeCacheRows(
	ctx context.Context,
	file *databaseFile,
	path string,
	base cacheState,
	next cacheState,
) (string, error) {
	revision := uuid.NewString()
	changedRows := 0

	err := file.write(
		ctx,
		cacheSpec,
		path,
		func(ctx context.Context, transaction *sql.Tx) error {
			stored, _, err := readRefresh(ctx, transaction)
			if err != nil {
				return err
			}

			current := base
			if stored == "" || stored != base.revision {
				current, err = readCacheState(ctx, transaction)
				if err != nil {
					return err
				}
			}

			changedRows, err = saveCacheChanges(ctx, transaction, current, next)
			if err != nil {
				return err
			}

			_, err = transaction.ExecContext(
				ctx,
				saveRefreshSQL,
				revision,
				next.completedAt.Format(time.RFC3339Nano),
			)

			return databaseFailure("save refresh", err)
		},
	)
	if err != nil {
		return "", err
	}

	slog.DebugContext(
		ctx,
		"conversation.index.cache_written",
		"concern",
		"conversation.index",
		"component",
		"conversation",
		"path",
		path,
		"records",
		len(next.records),
		"changed_rows",
		changedRows,
	)

	return revision, nil
}

func saveCacheChanges(
	ctx context.Context,
	transaction *sql.Tx,
	current cacheState,
	next cacheState,
) (int, error) {
	records, err := saveRowChanges(
		ctx,
		transaction,
		recordRows(current.records),
		recordRows(next.records),
		recordTable(),
	)
	if err != nil {
		return 0, err
	}

	stamps, err := saveRowChanges(ctx, transaction, current.stamps, next.stamps, stampTable())
	if err != nil {
		return 0, err
	}

	scanStates, err := saveRowChanges(
		ctx,
		transaction,
		current.multiStates,
		next.multiStates,
		scanStateTable(),
	)
	if err != nil {
		return 0, err
	}

	return records + stamps + scanStates, nil
}

// rowTable supplies the operations of one cache table.
type rowTable[Key comparable, Row cacheRow] struct {
	saveSQL   string
	deleteSQL string
	compare   func(left Key, right Key) int
	equal     func(left Row, right Row) bool
	save      func(ctx context.Context, statement *sql.Stmt, key Key, body string) error
	remove    func(ctx context.Context, statement *sql.Stmt, key Key) error
}

func recordTable() rowTable[recordRow, Record] {
	return rowTable[recordRow, Record]{
		saveSQL:   saveRecordSQL,
		deleteSQL: deleteRecordSQL,
		compare:   compareRecordRows,
		equal:     sameRecord,
		save: func(ctx context.Context, statement *sql.Stmt, row recordRow, body string) error {
			_, err := statement.ExecContext(ctx, row.conversationID, row.occurrence, body)

			return databaseFailure("save record", err)
		},
		remove: func(ctx context.Context, statement *sql.Stmt, row recordRow) error {
			_, err := statement.ExecContext(ctx, row.conversationID, row.occurrence)

			return databaseFailure("delete record", err)
		},
	}
}

func stampTable() rowTable[string, FileStamp] {
	return rowTable[string, FileStamp]{
		saveSQL:   saveStampSQL,
		deleteSQL: deleteStampSQL,
		compare:   strings.Compare,
		equal:     FileStamp.Equal,
		save: func(ctx context.Context, statement *sql.Stmt, key string, body string) error {
			artifactPath, selector := splitRecordKey(key)
			_, err := statement.ExecContext(ctx, artifactPath, selector, body)

			return databaseFailure("save stamp", err)
		},
		remove: func(ctx context.Context, statement *sql.Stmt, key string) error {
			artifactPath, selector := splitRecordKey(key)
			_, err := statement.ExecContext(ctx, artifactPath, selector)

			return databaseFailure("delete stamp", err)
		},
	}
}

func scanStateTable() rowTable[string, MultiConversationScanState] {
	return rowTable[string, MultiConversationScanState]{
		saveSQL:   saveScanStateSQL,
		deleteSQL: deleteScanStateSQL,
		compare:   strings.Compare,
		equal:     MultiConversationScanState.Equal,
		save: func(ctx context.Context, statement *sql.Stmt, key string, body string) error {
			_, err := statement.ExecContext(ctx, key, body)

			return databaseFailure("save scan state", err)
		},
		remove: func(ctx context.Context, statement *sql.Stmt, key string) error {
			_, err := statement.ExecContext(ctx, key)

			return databaseFailure("delete scan state", err)
		},
	}
}

func saveRowChanges[Key comparable, Row cacheRow](
	ctx context.Context,
	transaction *sql.Tx,
	current map[Key]Row,
	next map[Key]Row,
	table rowTable[Key, Row],
) (int, error) {
	removed := make([]Key, 0)

	for key := range current {
		if _, found := next[key]; !found {
			removed = append(removed, key)
		}
	}

	saved := make([]Key, 0)

	for key, row := range next {
		if previous, found := current[key]; !found || !table.equal(previous, row) {
			saved = append(saved, key)
		}
	}

	// Sorted inserts fill the pages of a new table without gaps.
	slices.SortFunc(removed, table.compare)
	slices.SortFunc(saved, table.compare)

	if err := withStatement(
		ctx,
		transaction,
		table.deleteSQL,
		removed,
		func(statement *sql.Stmt, key Key) error {
			return table.remove(ctx, statement, key)
		},
	); err != nil {
		return 0, err
	}

	if err := withStatement(
		ctx,
		transaction,
		table.saveSQL,
		saved,
		func(statement *sql.Stmt, key Key) error {
			body, err := json.Marshal(next[key])
			if err != nil {
				return databaseFailure("encode row", err)
			}

			return table.save(ctx, statement, key, string(body))
		},
	); err != nil {
		return 0, err
	}

	return len(removed) + len(saved), nil
}

// withStatement prepares query once and runs it for each key.
func withStatement[Key comparable](
	ctx context.Context,
	transaction *sql.Tx,
	query string,
	keys []Key,
	run func(statement *sql.Stmt, key Key) error,
) error {
	if len(keys) == 0 {
		return nil
	}

	statement, err := transaction.PrepareContext(ctx, query)
	if err != nil {
		return databaseFailure("prepare statement", err)
	}

	defer func() { _ = statement.Close() }()

	for _, key := range keys {
		if err := run(statement, key); err != nil {
			return err
		}
	}

	return nil
}

// sameRecord compares the stored form after a failed direct comparison. A
// decoded time and a file time can store one instant in different ways.
func sameRecord(left Record, right Record) bool {
	if reflect.DeepEqual(left, right) {
		return true
	}

	leftBody, leftErr := json.Marshal(left)
	rightBody, rightErr := json.Marshal(right)

	return leftErr == nil && rightErr == nil && bytes.Equal(leftBody, rightBody)
}
