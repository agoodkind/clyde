// Package files keeps authenticated adapter uploads in private local storage.
package files

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "github.com/mattn/go-sqlite3" // Register the SQLite driver.
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/config"
)

//go:embed sql/create.sql
var createSQL string

//go:embed sql/schema.sql
var schemaSQL string

//go:embed sql/read.sql
var readSQL string

//go:embed sql/list.sql
var listSQL string

//go:embed sql/cursor.sql
var cursorSQL string

//go:embed sql/remove.sql
var removeSQL string

const (
	fileObject = "file"
	// Prefix distinguishes Clyde uploads from remotely stored files.
	Prefix = "file-clyde-"
	// MaxBytes bounds a single upload before it enters storage.
	MaxBytes = 512 << 20
	// Retention limits how long a file remains available.
	Retention = 30 * 24 * time.Hour
)

var (
	// ErrNotFound covers unknown, expired and deleted files.
	ErrNotFound = errors.New("file does not exist or has expired")
	// ErrInvalid reports invalid upload fields.
	ErrInvalid = errors.New("invalid filename, purpose, or expiration")
	// ErrCursor indicates that after does not identify a current file.
	ErrCursor = errors.New("supply an existing file ID for after or restart the listing")
	// ErrSize reports a file outside the supported size range.
	ErrSize             = errors.New("file must contain between 1 byte and 512 MiB")
	errMissingDirectory = errors.New("configure the adapter file store")
)

// Store shares a file catalog across listeners and daemon generations.
type Store struct {
	Dir    string
	openAI *openAIReader
}

// File records metadata for one completed upload.
type File struct {
	ID        string `json:"id"`
	Object    string `json:"object"`
	Filename  string `json:"filename"`
	Purpose   string `json:"purpose"`
	Bytes     int64  `json:"bytes"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at"`
	Status    string `json:"status"`
	MIMEType  string `json:"-"`
}

// Upload supplies metadata separately from the content stream.
type Upload struct {
	Filename string
	Purpose  string
	MIMEType string
	TTL      time.Duration
}

// Query selects one page in creation order.
type Query struct {
	After     string
	Purpose   string
	Ascending bool
	Limit     int
}

// DefaultStore locates the adapter's private file directory.
//
// Listeners in one daemon use the same state directory.
//
// Layout:
//   - adapter/files/index.db stores metadata.
//   - adapter/files/file-clyde-* stores the content.
func DefaultStore() Store {
	return Store{Dir: filepath.Join(config.DefaultStateDir(), "adapter", "files"), openAI: nil}
}

func storageError(ctx context.Context, operation string, err error) error {
	slog.WarnContext(ctx, "adapter.files.failed", "operation", operation, "err", err)

	return fmt.Errorf("adapter files: %s: %w", operation, err)
}

// Save stores the bytes privately before publishing metadata.
//
// Only Clyde-generated IDs select paths on disk.
//
// Results:
//   - file: metadata for the completed upload.
//   - error: invalid upload, read failure, or storage failure.
func (store Store) Save(ctx context.Context, upload Upload, source io.Reader) (File, error) {
	var file File
	if upload.TTL == 0 {
		upload.TTL = Retention
	}

	if upload.TTL < time.Hour || upload.TTL > Retention ||
		strings.TrimSpace(upload.Filename) == "" ||
		upload.Purpose == "" {
		return file, ErrInvalid
	}

	database, err := store.open(ctx)
	if err != nil {
		return file, err
	}
	defer database.Close()

	if _, err = store.remove(ctx, database, ""); err != nil {
		return file, err
	}

	file.ID = Prefix + uuid.NewString()
	path, err := store.contentPath(file.ID)
	if err != nil {
		return file, err
	}

	output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return file, storageError(ctx, "create content", err)
	}

	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(path)
		}
	}()
	size, copyErr := io.Copy(output, io.LimitReader(source, MaxBytes+1))
	closeErr := output.Close()
	if err = errors.Join(copyErr, closeErr); err != nil {
		return file, storageError(ctx, "write content", err)
	}

	if size == 0 || size > MaxBytes {
		return file, ErrSize
	}

	start := clock.Now()
	file.Filename = upload.Filename
	file.Object = fileObject
	file.Purpose = upload.Purpose
	file.Bytes = size
	file.CreatedAt = start.Unix()
	file.ExpiresAt = start.Add(upload.TTL).Unix()
	file.Status = "processed"
	file.MIMEType = upload.MIMEType
	if _, err = database.ExecContext(
		ctx,
		createSQL,
		file.ID,
		file.Filename,
		file.Purpose,
		file.MIMEType,
		file.Bytes,
		file.CreatedAt,
		file.ExpiresAt,
	); err != nil {
		return file, storageError(ctx, "save metadata", err)
	}

	committed = true
	slog.DebugContext(ctx, "adapter.files.saved", "bytes", size, "expires_at", file.ExpiresAt)

	return file, nil
}

func (file *File) finish() {
	file.Object = fileObject
	file.Status = "processed"
}

// Resolve opens a file by its opaque identifier.
//
// Callers must close the returned stream.
//
// Results:
//   - file and reader: metadata and contents of a current upload.
//   - error: unknown identifier, expired upload, or storage failure.
func (store Store) Resolve(ctx context.Context, fileID string) (File, io.ReadCloser, error) {
	if store.openAI != nil && !strings.HasPrefix(fileID, Prefix) {
		return store.openAI.resolve(ctx, fileID)
	}

	var file File
	path, err := store.contentPath(fileID)
	if err != nil {
		return file, nil, err
	}

	database, err := store.open(ctx)
	if err != nil {
		return file, nil, err
	}
	defer database.Close()

	if _, err = store.remove(ctx, database, ""); err != nil {
		return file, nil, err
	}

	err = database.QueryRowContext(ctx, readSQL, fileID, clock.Now().Unix()).Scan(
		&file.ID,
		&file.Filename,
		&file.Purpose,
		&file.MIMEType,
		&file.Bytes,
		&file.CreatedAt,
		&file.ExpiresAt,
	)
	file.finish()
	if errors.Is(err, sql.ErrNoRows) {
		return file, nil, ErrNotFound
	}

	if err != nil {
		return file, nil, storageError(ctx, "read metadata", err)
	}

	reader, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return file, nil, ErrNotFound
	}

	if err != nil {
		return file, nil, storageError(ctx, "open content", err)
	}

	return file, reader, nil
}

// List returns current uploads matching the selected page.
//
// The cursor identifies the last record on the previous page.
//
// Results:
//   - records and more: current page and availability of another page.
//   - error: invalid query or storage failure.
func (store Store) List(ctx context.Context, query Query) ([]File, bool, error) {
	if query.Limit <= 0 || query.Limit > 10000 {
		return nil, false, ErrInvalid
	}

	database, err := store.open(ctx)
	if err != nil {
		return nil, false, err
	}
	defer database.Close()

	if _, err = store.remove(ctx, database, ""); err != nil {
		return nil, false, err
	}

	now := clock.Now().Unix()
	var after int64
	if query.After != "" {
		err = database.QueryRowContext(ctx, cursorSQL, query.After, now).Scan(&after)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrCursor
		}

		if err != nil {
			return nil, false, storageError(ctx, "read file cursor", err)
		}
	}

	rows, err := database.QueryContext(
		ctx,
		listSQL,
		sql.Named("now", now),
		sql.Named("purpose", query.Purpose),
		sql.Named("asc", query.Ascending),
		sql.Named("after", after),
		sql.Named("limit", query.Limit+1),
	)
	if err != nil {
		return nil, false, storageError(ctx, "list files", err)
	}
	defer rows.Close()

	page := make([]File, 0)

	for rows.Next() {
		if len(page) == query.Limit {
			return page, true, nil
		}

		var file File
		scanErr := rows.Scan(
			&file.ID,
			&file.Filename,
			&file.Purpose,
			&file.MIMEType,
			&file.Bytes,
			&file.CreatedAt,
			&file.ExpiresAt,
		)
		file.finish()
		if scanErr != nil {
			return nil, false, storageError(ctx, "read file metadata", scanErr)
		}

		page = append(page, file)
	}

	if err = rows.Err(); err != nil {
		return nil, false, storageError(ctx, "iterate files", err)
	}

	return page, false, nil
}

// Delete forgets an upload and removes its private content.
//
// Explicit deletion acts only on the requested ID.
//
// Results:
//   - error: unknown identifier or storage failure.
func (store Store) Delete(ctx context.Context, fileID string) error {
	if _, err := store.contentPath(fileID); err != nil {
		return err
	}

	database, err := store.open(ctx)
	if err != nil {
		return err
	}
	defer database.Close()

	found, err := store.remove(ctx, database, fileID)
	if err != nil {
		return err
	}

	if !found {
		return ErrNotFound
	}

	slog.DebugContext(ctx, "adapter.files.deleted")

	return nil
}

func (store Store) open(ctx context.Context) (*sql.DB, error) {
	if store.Dir == "" {
		return nil, errMissingDirectory
	}

	dir, err := filepath.Abs(store.Dir)
	if err != nil {
		return nil, storageError(ctx, "resolve directory", err)
	}

	if err = os.MkdirAll(dir, 0o700); err != nil {
		return nil, storageError(ctx, "create directory", err)
	}

	if err = os.Chmod(dir, 0o700); err != nil {
		return nil, storageError(ctx, "protect directory", err)
	}

	path := filepath.Join(dir, "index.db")
	location := url.URL{
		Scheme:   fileObject,
		Path:     path,
		RawQuery: "mode=rwc&_busy_timeout=5000&_txlock=immediate",
	}
	database, err := sql.Open("sqlite3", location.String())
	if err != nil {
		return nil, storageError(ctx, "open catalog", err)
	}

	if _, err = database.ExecContext(ctx, schemaSQL); err != nil {
		_ = database.Close()

		return nil, storageError(ctx, "initialize catalog", err)
	}

	if err = os.Chmod(path, 0o600); err != nil {
		_ = database.Close()

		return nil, storageError(ctx, "protect catalog", err)
	}

	return database, nil
}

func (store Store) contentPath(fileID string) (string, error) {
	suffix, ok := strings.CutPrefix(fileID, Prefix)
	if !ok || len(suffix) != 36 || uuid.Validate(suffix) != nil {
		return "", ErrNotFound
	}

	return filepath.Join(store.Dir, fileID), nil
}

func (store Store) remove(ctx context.Context, database *sql.DB, fileID string) (bool, error) {
	transaction, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, storageError(ctx, "start file deletion", err)
	}

	defer func() { _ = transaction.Rollback() }()

	now := clock.Now().Unix()
	rows, err := transaction.QueryContext(ctx, removeSQL, fileID, now)
	if err != nil {
		return false, storageError(ctx, "delete metadata", err)
	}
	defer rows.Close()

	found := false
	removed := 0

	for rows.Next() {
		var deleted string
		var expires int64
		if err = rows.Scan(&deleted, &expires); err != nil {
			return false, storageError(ctx, "scan deleted file", err)
		}

		path, pathErr := store.contentPath(deleted)
		if pathErr != nil {
			return false, pathErr
		}

		if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, storageError(ctx, "delete content", err)
		}

		if fileID == deleted && expires > now {
			found = true
		}

		removed++
	}

	if err = rows.Err(); err != nil {
		return false, storageError(ctx, "remove files", err)
	}

	if err = transaction.Commit(); err != nil {
		return false, storageError(ctx, "commit file deletion", err)
	}

	if removed > 0 {
		slog.DebugContext(ctx, "adapter.files.removed", "count", removed)
	}

	return found, nil
}
