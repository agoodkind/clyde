package capture

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

const (
	stateTablesSchemaVersion       = 1
	stateLegacyImportSchemaVersion = 2
	stateWireHealSchemaVersion     = 3
	stateSchemaVersion             = stateWireHealSchemaVersion
	stateFileName                  = "state.db"
)

//go:embed state_schema.sql
var stateSchemaSQL string

//go:embed sql/state_migration_2.sql
var stateMigration2SQL string

//go:embed sql/state_migration_3.sql
var stateMigration3SQL string

//go:embed sql/state_attach_legacy.sql
var stateAttachLegacySQL string

//go:embed sql/state_detach_legacy.sql
var stateDetachLegacySQL string

//go:embed sql/state_legacy_tables.sql
var stateLegacyTablesSQL string

//go:embed sql/state_copy_legacy_table.sql
var stateCopyLegacyTableSQL string

type stateMigration struct {
	version int
	query   string
}

type legacyCopySkip string

const (
	legacyCopyNotSkipped  legacyCopySkip = ""
	legacyCopySkipUnset   legacyCopySkip = "legacy_path_unset"
	legacyCopySkipMissing legacyCopySkip = "legacy_file_missing"
	legacyCopySkipEmpty   legacyCopySkip = "legacy_file_empty"
)

var stateTableNames = []string{
	"drift_shapes",
	"baselines",
	"baseline_diffs",
	"drift_checks",
	"wire_heal_rules",
}

var stateMigrations = []stateMigration{
	{version: stateTablesSchemaVersion, query: stateSchemaSQL},
	{version: stateLegacyImportSchemaVersion, query: stateMigration2SQL},
	{version: stateWireHealSchemaVersion, query: stateMigration3SQL},
}

// StatePath returns the state database path inside a capture directory.
//
// The capture store and the daemon hard reset both read state.db at this path.
//
//	StatePath("/var/state/clyde/mitm") == "/var/state/clyde/mitm/state.db"
func StatePath(dir string) string {
	return filepath.Join(dir, stateFileName)
}

func (s *Store) statePath() string {
	return StatePath(s.cfg.Dir)
}

func (s *Store) openStateDatabase(ctx context.Context) (*sql.DB, error) {
	timings := &openTimings{steps: nil}
	stateDB, err := openStateWriter(ctx, s.statePath(), s.log, timings)
	if err != nil {
		return nil, err
	}

	if err := timings.measure(
		"copy_legacy_state",
		func() error {
			return copyLegacyState(ctx, stateDB, s.cfg.LegacyDBPath, s.log)
		},
	); err != nil {
		_ = stateDB.Close()

		return nil, err
	}

	timings.log(ctx, s.log, s.statePath())

	return stateDB, nil
}

func openStateWriter(
	ctx context.Context,
	path string,
	log *slog.Logger,
	timings *openTimings,
) (*sql.DB, error) {
	database, err := sql.Open("sqlite3", writerDSN(path))
	if err != nil {
		log.WarnContext(ctx, "mitm.capture.open_state_writer_failed", "path", path, "err", err)

		return nil, fmt.Errorf("capture: open state sqlite %s: %w", path, err)
	}

	database.SetMaxOpenConns(1)
	var version int
	if err := timings.measure(
		"read_state_user_version",
		func() error {
			var readErr error

			version, readErr = readUserVersion(ctx, database)

			return readErr
		},
	); err != nil {
		_ = database.Close()

		return nil, err
	}

	if version < stateSchemaVersion {
		if err := timings.measure(
			"apply_state_schema",
			func() error {
				return applyStateSchema(ctx, database, path, version, log)
			},
		); err != nil {
			_ = database.Close()

			return nil, err
		}
	}

	if err := os.Chmod(path, dbFileMode); err != nil {
		log.WarnContext(ctx, "mitm.capture.chmod_failed", "path", path, "err", err)
	}

	return database, nil
}

func applyStateSchema(
	ctx context.Context,
	database *sql.DB,
	path string,
	version int,
	log *slog.Logger,
) error {
	for _, migration := range stateMigrations {
		if migration.version <= version {
			continue
		}

		if _, err := database.ExecContext(ctx, migration.query); err != nil {
			log.WarnContext(
				ctx,
				"mitm.capture.apply_state_schema_failed",
				"path",
				path,
				"version",
				migration.version,
				"err",
				err,
			)

			return fmt.Errorf(
				"capture: apply state schema %d to %s: %w",
				migration.version,
				path,
				err,
			)
		}
	}

	if version == 0 {
		return nil
	}

	return writeStateUserVersion(ctx, database, log)
}

func writeStateUserVersion(ctx context.Context, database *sql.DB, log *slog.Logger) error {
	pragma := fmt.Sprintf("PRAGMA user_version = %d", stateSchemaVersion)
	if _, err := database.ExecContext(ctx, pragma); err != nil {
		log.WarnContext(ctx, "mitm.capture.write_state_user_version_failed", "err", err)

		return fmt.Errorf("capture: write state user_version: %w", err)
	}

	return nil
}

func copyLegacyState(
	ctx context.Context,
	state *sql.DB,
	legacyPath string,
	log *slog.Logger,
) error {
	version, err := readUserVersion(ctx, state)
	if err != nil {
		return err
	}

	if version != 0 {
		return nil
	}

	skipReason, err := legacyCopySkipReason(ctx, legacyPath, log)
	if err != nil {
		return err
	}

	if skipReason == legacyCopyNotSkipped {
		if err := copyLegacyTables(ctx, state, legacyPath, log); err != nil {
			return err
		}
	} else {
		log.InfoContext(
			ctx,
			"mitm.capture.legacy_state_copy_skipped",
			"legacy_path",
			legacyPath,
			"reason",
			string(skipReason),
		)
	}

	return writeStateUserVersion(ctx, state, log)
}

func legacyCopySkipReason(
	ctx context.Context,
	legacyPath string,
	log *slog.Logger,
) (legacyCopySkip, error) {
	if legacyPath == "" {
		return legacyCopySkipUnset, nil
	}

	info, err := os.Stat(legacyPath)
	if errors.Is(err, fs.ErrNotExist) {
		return legacyCopySkipMissing, nil
	}

	if err != nil {
		log.WarnContext(
			ctx,
			"mitm.capture.stat_legacy_state_failed",
			"path",
			legacyPath,
			"err",
			err,
		)

		return legacyCopyNotSkipped, fmt.Errorf(
			"capture: stat legacy state %s: %w",
			legacyPath,
			err,
		)
	}

	if info.Size() == 0 {
		return legacyCopySkipEmpty, nil
	}

	return legacyCopyNotSkipped, nil
}

func copyLegacyTables(
	ctx context.Context,
	state *sql.DB,
	legacyPath string,
	log *slog.Logger,
) error {
	connection, err := state.Conn(ctx)
	if err != nil {
		log.WarnContext(ctx, "mitm.capture.reserve_state_connection_failed", "err", err)

		return fmt.Errorf("capture: reserve state connection: %w", err)
	}

	defer func() { _ = connection.Close() }()

	if _, err := connection.ExecContext(
		ctx,
		stateAttachLegacySQL,
		"file:"+legacyPath+"?mode=ro",
	); err != nil {
		log.WarnContext(
			ctx,
			"mitm.capture.attach_legacy_state_failed",
			"path",
			legacyPath,
			"err",
			err,
		)

		return fmt.Errorf("capture: attach legacy state %s: %w", legacyPath, err)
	}

	copyErr := copyAttachedLegacyTables(ctx, connection, log)
	_, detachErr := connection.ExecContext(context.WithoutCancel(ctx), stateDetachLegacySQL)
	if detachErr != nil {
		log.WarnContext(
			ctx,
			"mitm.capture.detach_legacy_state_failed",
			"path",
			legacyPath,
			"err",
			detachErr,
		)

		return errors.Join(
			copyErr,
			fmt.Errorf("capture: detach legacy state %s: %w", legacyPath, detachErr),
		)
	}

	return copyErr
}

func copyAttachedLegacyTables(ctx context.Context, connection *sql.Conn, log *slog.Logger) error {
	tables, err := legacyStateTables(ctx, connection, log)
	if err != nil {
		return err
	}

	transaction, err := connection.BeginTx(ctx, nil)
	if err != nil {
		log.WarnContext(ctx, "mitm.capture.legacy_state_tx_begin_failed", "err", err)

		return fmt.Errorf("capture: begin legacy state copy: %w", err)
	}

	defer func() { _ = transaction.Rollback() }()
	copiedRows := make(map[string]int64, len(tables))

	for _, table := range tables {
		query := strings.ReplaceAll(stateCopyLegacyTableSQL, "{{table}}", table)
		result, err := transaction.ExecContext(ctx, query)
		if err != nil {
			log.WarnContext(
				ctx,
				"mitm.capture.copy_legacy_state_failed",
				"table",
				table,
				"err",
				err,
			)

			return fmt.Errorf("capture: copy legacy %s: %w", table, err)
		}

		copied, err := result.RowsAffected()
		if err != nil {
			log.WarnContext(
				ctx,
				"mitm.capture.copy_legacy_state_failed",
				"table",
				table,
				"err",
				err,
			)

			return fmt.Errorf("capture: count copied legacy %s rows: %w", table, err)
		}

		copiedRows[table] = copied
	}

	if err := transaction.Commit(); err != nil {
		log.WarnContext(ctx, "mitm.capture.legacy_state_commit_failed", "err", err)

		return fmt.Errorf("capture: commit legacy state copy: %w", err)
	}

	log.InfoContext(ctx, "mitm.capture.legacy_state_copied", "copied_rows", copiedRows)

	return nil
}

func legacyStateTables(
	ctx context.Context,
	connection *sql.Conn,
	log *slog.Logger,
) ([]string, error) {
	rows, err := connection.QueryContext(ctx, stateLegacyTablesSQL)
	if err != nil {
		log.WarnContext(ctx, "mitm.capture.inspect_legacy_state_failed", "err", err)

		return nil, fmt.Errorf("capture: inspect legacy state tables: %w", err)
	}

	defer func() { _ = rows.Close() }()
	present := make(map[string]bool, len(stateTableNames))

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			log.WarnContext(ctx, "mitm.capture.inspect_legacy_state_failed", "err", err)

			return nil, fmt.Errorf("capture: scan legacy state table: %w", err)
		}

		present[name] = true
	}

	if err := rows.Err(); err != nil {
		log.WarnContext(ctx, "mitm.capture.inspect_legacy_state_failed", "err", err)

		return nil, fmt.Errorf("capture: inspect legacy state tables: %w", err)
	}

	tables := make([]string, 0, len(stateTableNames))

	for _, table := range stateTableNames {
		if present[table] {
			tables = append(tables, table)
		}
	}

	return tables, nil
}

type stateSource struct {
	database *sql.DB
	path     string
}

func openLegacyReadHandle(ctx context.Context, path string, log *slog.Logger) (*sql.DB, error) {
	if path == "" {
		return nil, nil
	}

	timings := &openTimings{steps: nil}
	database, err := openReadHandle(ctx, path, "open_legacy_state_read_handle", log, timings)
	if err != nil {
		return nil, err
	}

	database.SetMaxIdleConns(0)
	timings.log(ctx, log, path)

	return database, nil
}

func (s *Store) stateReadSource(ctx context.Context) (stateSource, bool, error) {
	noSource := stateSource{database: nil, path: ""}
	if s == nil || s.stateRDB == nil {
		return noSource, false, nil
	}

	if s.fileExists(ctx, s.statePath()) {
		return stateSource{database: s.stateRDB, path: s.statePath()}, true, nil
	}

	if s.legacyRDB == nil {
		return noSource, false, nil
	}

	skipReason, err := legacyCopySkipReason(ctx, s.cfg.LegacyDBPath, s.log)
	if err != nil {
		return noSource, false, err
	}

	if skipReason != legacyCopyNotSkipped {
		return noSource, false, nil
	}

	return stateSource{database: s.legacyRDB, path: s.cfg.LegacyDBPath}, true, nil
}

func (s *Store) fileExists(ctx context.Context, path string) bool {
	_, err := os.Stat(path)
	if err == nil {
		return true
	}

	if !errors.Is(err, fs.ErrNotExist) {
		s.log.WarnContext(ctx, "mitm.capture.stat_state_failed", "path", path, "err", err)

		return true
	}

	return false
}

func (s *Store) isMissingState(ctx context.Context, source stateSource, err error) bool {
	if err == nil {
		return false
	}

	if strings.Contains(err.Error(), "no such table") {
		return true
	}

	return !s.fileExists(ctx, source.path)
}
