package conversation

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

const (
	observedDatabaseFilename = "observed-requests.db"
	observedDirectoryMode    = os.FileMode(0o700)
)

//go:embed sql/observed/schema.sql
var observedSchemaSQL string

//go:embed sql/observed/read_pairs.sql
var readPairsSQL string

//go:embed sql/observed/save_pair.sql
var savePairSQL string

//go:embed sql/observed/read_import.sql
var readImportSQL string

//go:embed sql/observed/save_import.sql
var saveImportSQL string

// A scan cannot derive the observed requests again. A damaged database keeps
// its bytes under another name.
var observedSpec = databaseSpec{
	name:        "observed requests",
	schema:      observedSchemaSQL,
	version:     observedRequestsFormatVersion,
	keepDamaged: true,
}

// observedPair is one row: a provider request ID and a conversation that
// issued the request.
type observedPair struct {
	requestID      string
	conversationID string
}

// importedFile identifies the content of the JSON file that the database
// already contains. An earlier version changes the file after a downgrade,
// and the next upgrade imports it again.
type importedFile struct {
	size       int64
	modifiedNS int64
}

func inspectImport(path string) (importedFile, bool) {
	info, err := os.Stat(path)
	if err == nil {
		return importedFile{size: info.Size(), modifiedNS: info.ModTime().UnixNano()}, true
	}

	if !errors.Is(err, os.ErrNotExist) {
		slog.Warn(
			"conversation.observed_requests.inspect_failed",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)
	}

	return importedFile{size: 0, modifiedNS: 0}, false
}

func (idx *Index) observedDatabasePath() string {
	if idx.retainedPath == "" {
		return ""
	}

	return filepath.Join(filepath.Dir(idx.retainedPath), observedDatabaseFilename)
}

func legacyObservedPath(databasePath string) string {
	return filepath.Join(filepath.Dir(databasePath), observedRequestsFilename)
}

// loadObservedRequests reads the database and a JSON file that the database
// does not contain. A failure leaves the readable part in use, and the next
// refresh repairs the database. The caller must lock idx.mu.
func (idx *Index) loadObservedRequests(ctx context.Context) {
	path := idx.observedDatabasePath()
	if idx.observedLoaded || path == "" {
		return
	}

	observed := make(observedRequestMap)
	imported := importedFile{size: 0, modifiedNS: 0}

	_, err := readDatabase(
		ctx,
		observedSpec,
		path,
		func(ctx context.Context, transaction *sql.Tx) error {
			var readErr error
			observed, imported, readErr = readObservedRows(ctx, transaction)

			return readErr
		},
	)

	idx.observedStale = err != nil

	legacy, _, changed := readChangedImport(legacyObservedPath(path), imported)
	if changed {
		idx.observedStale = true
	}

	for _, pair := range legacy {
		observed = addObservedRequestInPlace(observed, pair.requestID, pair.conversationID)
	}

	idx.observedRequests = observed
	idx.observedLoaded = true
}

// readChangedImport returns the pairs of the JSON file if its content differs
// from imported. An unreadable file produces a log entry and is not an import.
// The next start reads it again.
func readChangedImport(path string, imported importedFile) ([]observedPair, importedFile, bool) {
	current, found := inspectImport(path)
	if !found || current == imported {
		return nil, imported, false
	}

	observed, err := readObservedRequests(path)
	if err != nil {
		return nil, imported, false
	}

	pairs := make([]observedPair, 0, len(observed))

	for _, requestID := range slices.Sorted(maps.Keys(observed)) {
		for _, conversationID := range observed[requestID] {
			pairs = append(
				pairs,
				observedPair{requestID: requestID, conversationID: conversationID},
			)
		}
	}

	return pairs, current, true
}

func readObservedRows(
	ctx context.Context,
	transaction *sql.Tx,
) (observedRequestMap, importedFile, error) {
	observed := make(observedRequestMap)

	imported, err := readImport(ctx, transaction)
	if err != nil {
		return observed, imported, err
	}

	err = readRows(
		ctx,
		transaction,
		readPairsSQL,
		func(rows *sql.Rows) error {
			var pair observedPair
			if err := rows.Scan(&pair.requestID, &pair.conversationID); err != nil {
				return databaseFailure("scan observed request", err)
			}

			observed = addObservedRequestInPlace(observed, pair.requestID, pair.conversationID)

			return nil
		},
	)

	return observed, imported, err
}

func readImport(ctx context.Context, transaction *sql.Tx) (importedFile, error) {
	imported := importedFile{size: 0, modifiedNS: 0}

	err := transaction.QueryRowContext(ctx, readImportSQL).Scan(
		&imported.size,
		&imported.modifiedNS,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return imported, databaseFailure("read imported file", err)
	}

	return imported, nil
}

// observeRecords adds the current request of each record to the history. The
// next save writes the added pairs.
func (idx *Index) observeRecords(groups ...[]Record) {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	idx.queueObservedRecords(groups...)
}

// queueObservedRecords requires that the caller locks idx.mu.
func (idx *Index) queueObservedRecords(groups ...[]Record) {
	observed, added := mergeObservedRecords(idx.observedRequests, groups...)
	idx.observedRequests = observed

	if idx.unsavedRequests == nil {
		idx.unsavedRequests = make(map[observedPair]bool)
	}

	for _, pair := range added {
		idx.unsavedRequests[pair] = true
	}
}

// saveObservedRequests writes the pairs that the database does not contain. A
// failed write keeps them for the next save.
func (idx *Index) saveObservedRequests(ctx context.Context) error {
	path := idx.observedDatabasePath()

	idx.mu.Lock()
	stale := idx.observedStale

	pairs := make([]observedPair, 0, len(idx.unsavedRequests))
	for pair := range idx.unsavedRequests {
		pairs = append(pairs, pair)
	}

	idx.mu.Unlock()

	if path == "" || (!stale && len(pairs) == 0) {
		return nil
	}

	legacyPath := legacyObservedPath(path)

	if err := os.MkdirAll(filepath.Dir(idx.retainedPath), observedDirectoryMode); err != nil {
		return logDatabaseFailure(ctx, observedSpec, path, "create the folder of", err)
	}

	if err := idx.observedDatabase.write(
		ctx,
		observedSpec,
		path,
		func(ctx context.Context, transaction *sql.Tx) error {
			return writeObservedRows(ctx, transaction, legacyPath, stale, pairs)
		},
	); err != nil {
		return err
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()

	if stale {
		idx.observedStale = false
	}

	for _, pair := range pairs {
		delete(idx.unsavedRequests, pair)
	}

	return nil
}

// writeObservedRows inserts pairs and a JSON file that the database does not
// contain. The unique key ignores a pair that another process wrote first.
func writeObservedRows(
	ctx context.Context,
	transaction *sql.Tx,
	legacyPath string,
	verify bool,
	pairs []observedPair,
) error {
	if verify {
		// A full read finds damage in a page that the inserts do not read.
		if _, _, err := readObservedRows(ctx, transaction); err != nil {
			return err
		}
	}

	imported, err := readImport(ctx, transaction)
	if err != nil {
		return err
	}

	legacy, current, changed := readChangedImport(legacyPath, imported)
	if changed {
		if _, err := transaction.ExecContext(
			ctx,
			saveImportSQL,
			current.size,
			current.modifiedNS,
		); err != nil {
			return databaseFailure("save imported file", err)
		}
	}

	return withStatement(
		ctx,
		transaction,
		savePairSQL,
		append(legacy, pairs...),
		func(statement *sql.Stmt, pair observedPair) error {
			_, err := statement.ExecContext(ctx, pair.requestID, pair.conversationID)

			return databaseFailure("save observed request", err)
		},
	)
}
