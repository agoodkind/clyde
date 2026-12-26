// Package responsestore persists reusable Responses API input and output.
package responsestore

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3" // Register the SQLite driver.
	"goodkind.io/clyde/internal/config"
)

//go:embed sql/schema.sql
var schema string

//go:embed sql/write.sql
var insert string

//go:embed sql/read.sql
var read string

//go:embed sql/expire.sql
var expire string

//go:embed sql/delete.sql
var remove string

// Retention is the time a saved response stays available.
const Retention = 30 * 24 * time.Hour

// IDPrefix identifies a response saved by Clyde.
const IDPrefix = "resp_clyde_"

// ErrNotFound indicates an unknown or expired response.
var ErrNotFound = errors.New("saved response does not exist or has expired")

var errInvalidRecord = errors.New("saved response requires an ID, input, and output")

// Store manages an isolated SQLite file shared across authenticated listeners.
type Store struct {
	Dir string
}

// Record preserves the request input and final response as JSON.
type Record struct {
	ID string
	// Input stores an array of Responses input items in their original order.
	Input        json.RawMessage
	Output       json.RawMessage
	Provider     string
	UpstreamID   string
	Instructions string
}

// Default returns the daemon's saved response store.
//
// Daemon generations share this directory.
//
// Layout:
//   - adapter/responses/index.db contains records.
func Default() Store {
	return Store{Dir: filepath.Join(config.DefaultStateDir(), "adapter", "responses")}
}

// Save records a completed response and its input.
//
// Each response expires 30 days after the supplied time.
//
// Results:
//   - error: invalid record or persistence failure.
func (store Store) Save(ctx context.Context, record Record, now time.Time) error {
	if !strings.HasPrefix(record.ID, IDPrefix) ||
		!bytes.HasPrefix(bytes.TrimSpace(record.Input), []byte("[")) ||
		!json.Valid(record.Input) ||
		!json.Valid(record.Output) {
		return errInvalidRecord
	}

	database, err := store.open(ctx)
	if err != nil {
		return err
	}
	defer database.Close()

	if _, err := database.ExecContext(ctx, expire, now.Unix()); err != nil {
		return fail(ctx, "expire responses", err)
	}

	if _, err := database.ExecContext(
		ctx,
		insert,
		record.ID,
		now.Add(Retention).Unix(),
		[]byte(record.Input),
		[]byte(record.Output),
		record.Provider,
		record.UpstreamID,
		record.Instructions,
	); err != nil {
		return fail(ctx, "save response", err)
	}

	return nil
}

// Read retrieves reusable input and output by response ID.
//
// Expired responses are inaccessible even before cleanup.
//
// Results:
//   - record: copied JSON for the selected response.
//   - error: unknown response or persistence failure.
func (store Store) Read(ctx context.Context, responseID string, now time.Time) (Record, error) {
	var record Record
	database, err := store.open(ctx)
	if err != nil {
		return record, err
	}
	defer database.Close()

	var input, output []byte
	err = database.QueryRowContext(ctx, read, responseID, now.Unix()).Scan(
		&input,
		&output,
		&record.Provider,
		&record.UpstreamID,
		&record.Instructions,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return record, ErrNotFound
	}

	if err != nil {
		return record, fail(ctx, "read response", err)
	}

	record.ID = responseID
	record.Input = input
	record.Output = output

	return record, nil
}

// Delete removes a saved response.
//
// Clients can delete a response before its normal expiration.
//
// Results:
//   - error: unknown response or persistence failure.
func (store Store) Delete(ctx context.Context, responseID string, now time.Time) error {
	database, err := store.open(ctx)
	if err != nil {
		return err
	}
	defer database.Close()

	result, err := database.ExecContext(ctx, remove, responseID, now.Unix())
	if err != nil {
		return fail(ctx, "delete response", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return fail(ctx, "count deleted responses", err)
	}

	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

func (store Store) open(ctx context.Context) (*sql.DB, error) {
	if store.Dir == "" {
		return nil, errInvalidRecord
	}

	if err := os.MkdirAll(store.Dir, 0o700); err != nil {
		return nil, fail(ctx, "create response directory", err)
	}

	path := filepath.Join(store.Dir, "index.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fail(ctx, "open response file", err)
	}

	if err := file.Close(); err != nil {
		return nil, fail(ctx, "close response file", err)
	}

	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_busy_timeout=5000&_secure_delete=on"}
	database, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return nil, fail(ctx, "open response database", err)
	}

	if _, err := database.ExecContext(ctx, schema); err != nil {
		_ = database.Close()

		return nil, fail(ctx, "initialize response database", err)
	}

	return database, nil
}

func fail(ctx context.Context, operation string, err error) error {
	slog.WarnContext(
		ctx,
		"adapter.responses.store_failed",
		"operation",
		operation,
		"error_type",
		fmt.Sprintf("%T", err),
	)

	return fmt.Errorf("saved responses: %s: %w", operation, err)
}
