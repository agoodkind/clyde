package conversation

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/mattn/go-sqlite3"

	"goodkind.io/clyde/internal/util"
)

const (
	databaseFileMode      = os.FileMode(0o600)
	databaseLockSuffix    = ".lock"
	databaseLockRetry     = 10 * time.Millisecond
	databaseLockTimeout   = 30 * time.Second
	databaseDamagedSuffix = ".damaged"
)

// databaseError adds the failed operation to its cause. logDatabaseFailure
// writes one log entry with the path and the complete error.
type databaseError struct {
	operation string
	cause     error
	// invalid marks content that this version cannot use.
	invalid bool
}

func (failure *databaseError) Error() string {
	if failure.cause == nil {
		return failure.operation
	}

	return failure.operation + ": " + failure.cause.Error()
}

func (failure *databaseError) Unwrap() error {
	return failure.cause
}

// databaseFailure returns nil if cause is nil.
func databaseFailure(operation string, cause error) error {
	if cause == nil {
		return nil
	}

	return &databaseError{operation: operation, cause: cause, invalid: false}
}

func invalidDatabase(operation string, cause error) error {
	return &databaseError{operation: operation, cause: cause, invalid: true}
}

//go:embed sql/connection.sql
var connectionSQL string

//go:embed sql/read_version.sql
var readVersionSQL string

// databaseSpec defines one database of the index.
type databaseSpec struct {
	name    string
	schema  string
	version int
	// keepDamaged renames a damaged database. The other choice deletes it,
	// which is correct only for data that a scan can derive again.
	keepDamaged bool
}

// databaseFile writes one SQLite file. The zero value is ready to use. The
// connection closes after each write unless a worker retains it, because each
// close copies the log into the database and syncs.
type databaseFile struct {
	mu       sync.Mutex
	database *sql.DB
	// opened identifies the file of the open connection. Another process can
	// replace a damaged file at the same path.
	opened   os.FileInfo
	retained bool
}

func newDatabaseFile() databaseFile {
	return databaseFile{mu: sync.Mutex{}, database: nil, opened: nil, retained: false}
}

type databaseChange func(ctx context.Context, transaction *sql.Tx) error

func logDatabaseFailure(
	ctx context.Context,
	spec databaseSpec,
	path string,
	operation string,
	err error,
) error {
	slog.WarnContext(
		ctx,
		"conversation.database.failed",
		"concern",
		"conversation.index",
		"component",
		"conversation",
		"database",
		spec.name,
		"operation",
		operation,
		"path",
		path,
		"err",
		err,
	)

	return fmt.Errorf("%s %s: %w", operation, spec.name, err)
}

// databaseDamaged reports whether a new file must replace the database.
func databaseDamaged(err error) bool {
	for current := err; current != nil; current = errors.Unwrap(current) {
		if content, found := errors.AsType[*databaseError](current); found && content.invalid {
			return true
		}
	}

	var failure sqlite3.Error

	return errors.As(err, &failure) &&
		(failure.Code == sqlite3.ErrCorrupt || failure.Code == sqlite3.ErrNotADB)
}

// readDatabase runs read inside one snapshot. The first result is false when
// the file or its first transaction does not exist. It never creates a file.
func readDatabase(
	ctx context.Context,
	spec databaseSpec,
	path string,
	read databaseChange,
) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, logDatabaseFailure(ctx, spec, path, "inspect", err)
	}

	database, err := sql.Open("sqlite3", util.SQLiteReadOnlyDSN(path, false))
	if err != nil {
		return false, logDatabaseFailure(ctx, spec, path, "open", err)
	}

	defer func() { _ = database.Close() }()

	transaction, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, logDatabaseFailure(ctx, spec, path, "read", err)
	}

	defer func() { _ = transaction.Rollback() }()

	version, err := databaseVersion(ctx, transaction)
	if err != nil {
		return false, logDatabaseFailure(ctx, spec, path, "read", err)
	}

	if version == 0 {
		return false, nil
	}

	if version != spec.version {
		return false, logDatabaseFailure(ctx, spec, path, "read", versionError(version))
	}

	if err := read(ctx, transaction); err != nil {
		return false, logDatabaseFailure(ctx, spec, path, "read", err)
	}

	return true, nil
}

func versionError(version int) error {
	return invalidDatabase(
		"unsupported format version "+strconv.Itoa(version)+": run clyde daemon hard-reset",
		nil,
	)
}

func databaseVersion(ctx context.Context, transaction *sql.Tx) (int, error) {
	var version int
	if err := transaction.QueryRowContext(ctx, readVersionSQL).Scan(&version); err != nil {
		return 0, databaseFailure("read format version", err)
	}

	return version, nil
}

// write commits change in one transaction. The folder must exist. An advisory
// lock admits one writer at a time, and only its owner replaces a damaged
// file. After a replacement, write runs change again on the new file.
func (file *databaseFile) write(
	ctx context.Context,
	spec databaseSpec,
	path string,
	change databaseChange,
) error {
	file.mu.Lock()
	defer file.mu.Unlock()

	folder, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return logDatabaseFailure(ctx, spec, path, "open the folder of", err)
	}

	defer func() { _ = folder.Close() }()

	lock, err := lockDatabase(ctx, path)
	if err != nil {
		return logDatabaseFailure(ctx, spec, path, "lock", err)
	}

	defer func() { _ = lock.Unlock() }()

	err = file.commit(ctx, spec, folder, path, change)
	if databaseDamaged(err) {
		slog.WarnContext(
			ctx,
			"conversation.database.replaced",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)
		file.close(ctx, path)

		if err := removeDamagedDatabase(ctx, spec, folder, path); err != nil {
			return logDatabaseFailure(ctx, spec, path, "replace", err)
		}

		err = file.commit(ctx, spec, folder, path, change)
	}

	if err != nil || !file.retained {
		file.close(ctx, path)
	}

	if err != nil {
		return logDatabaseFailure(ctx, spec, path, "write", err)
	}

	return nil
}

func lockDatabase(ctx context.Context, path string) (*flock.Flock, error) {
	waitContext, cancel := context.WithTimeout(ctx, databaseLockTimeout)
	defer cancel()

	lock := flock.New(path+databaseLockSuffix, flock.SetPermissions(databaseFileMode))
	if _, err := lock.TryLockContext(waitContext, databaseLockRetry); err != nil {
		return nil, databaseFailure("wait for the writer lock", err)
	}

	return lock, nil
}

func (file *databaseFile) commit(
	ctx context.Context,
	spec databaseSpec,
	folder *os.Root,
	path string,
	change databaseChange,
) error {
	if err := file.open(ctx, folder, path); err != nil {
		return err
	}

	transaction, err := file.database.BeginTx(ctx, nil)
	if err != nil {
		return databaseFailure("begin", err)
	}

	defer func() { _ = transaction.Rollback() }()

	version, err := databaseVersion(ctx, transaction)
	if err != nil {
		return err
	}

	switch version {
	case spec.version:
	case 0:
		if err := createSchema(ctx, transaction, spec); err != nil {
			return err
		}
	default:
		return versionError(version)
	}

	if err := change(ctx, transaction); err != nil {
		return err
	}

	if err := transaction.Commit(); err != nil {
		return databaseFailure("commit", err)
	}

	return nil
}

func createSchema(ctx context.Context, transaction *sql.Tx, spec databaseSpec) error {
	if _, err := transaction.ExecContext(ctx, spec.schema); err != nil {
		return databaseFailure("create schema", err)
	}

	pragma := fmt.Sprintf("PRAGMA user_version = %d", spec.version)
	if _, err := transaction.ExecContext(ctx, pragma); err != nil {
		return databaseFailure("write format version", err)
	}

	return nil
}

func (file *databaseFile) open(ctx context.Context, folder *os.Root, path string) error {
	name := filepath.Base(path)

	current, err := folder.Stat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return databaseFailure("inspect", err)
	}

	if file.database != nil && current != nil && os.SameFile(current, file.opened) {
		return nil
	}

	file.close(ctx, path)

	if err := createDatabaseFile(folder, name); err != nil {
		return err
	}

	opened, err := folder.Stat(name)
	if err != nil {
		return databaseFailure("inspect", err)
	}

	database, err := sql.Open("sqlite3", util.SQLiteWALWriterDSN(path))
	if err != nil {
		return databaseFailure("open", err)
	}

	// The connection settings apply to one connection.
	database.SetMaxOpenConns(1)

	if _, err := database.ExecContext(ctx, connectionSQL); err != nil {
		_ = database.Close()

		return databaseFailure("configure", err)
	}

	file.database = database
	file.opened = opened

	return nil
}

// createDatabaseFile makes the file private before SQLite opens it. SQLite
// gives its log files the permissions of the database.
func createDatabaseFile(folder *os.Root, name string) error {
	created, err := folder.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, databaseFileMode)
	if errors.Is(err, os.ErrExist) {
		return nil
	}

	if err != nil {
		return databaseFailure("create", err)
	}

	if err := created.Close(); err != nil {
		return databaseFailure("create", err)
	}

	return nil
}

func (file *databaseFile) close(ctx context.Context, path string) {
	if file.database == nil {
		return
	}

	if err := file.database.Close(); err != nil {
		slog.WarnContext(
			ctx,
			"conversation.database.close_failed",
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

	file.database = nil
	file.opened = nil
}

// retain keeps the connection open between writes until release.
func (file *databaseFile) retain() {
	file.mu.Lock()
	defer file.mu.Unlock()

	file.retained = true
}

func (file *databaseFile) release(ctx context.Context, path string) {
	file.mu.Lock()
	defer file.mu.Unlock()

	file.retained = false
	file.close(ctx, path)
}

// removeDamagedDatabase runs under the advisory lock. It removes the database
// after its log files. The next write repeats the removal after a crash.
func removeDamagedDatabase(
	ctx context.Context,
	spec databaseSpec,
	folder *os.Root,
	path string,
) error {
	name := filepath.Base(path)
	kept := util.SQLiteFilePaths(name + databaseDamagedSuffix)

	for index, current := range util.SQLiteFilePaths(name) {
		var err error
		if spec.keepDamaged {
			err = folder.Rename(current, kept[index])
		} else {
			err = folder.Remove(current)
		}

		if err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.WarnContext(
				ctx,
				"conversation.database.remove_failed",
				"concern",
				"conversation.index",
				"component",
				"conversation",
				"path",
				current,
				"err",
				err,
			)

			return fmt.Errorf("remove damaged file %s: %w", current, err)
		}
	}

	return nil
}
