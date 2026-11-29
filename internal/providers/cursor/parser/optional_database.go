package parser

import (
	"context"
	"database/sql"
	"log/slog"
	"os"

	cursorstore "goodkind.io/clyde/internal/providers/cursor/store"
)

// databaseAvailability distinguishes an absent database from a failed attempt
// to inspect or open one. A failed attempt cannot establish whether the
// database contains a record.
type databaseAvailability uint8

const (
	databaseAvailabilityOpen databaseAvailability = iota
	databaseAvailabilityAbsent
	databaseAvailabilityUnreadable
)

func openOptionalDatabase(
	ctx context.Context,
	path string,
	component string,
) (*sql.DB, databaseAvailability) {
	if _, err := os.Stat(path); err != nil {
		if cursorstore.StatSaysAbsent(err, path) {
			return nil, databaseAvailabilityAbsent
		}

		slog.WarnContext(
			ctx,
			"providers.cursor.parser.stat_db_failed",
			"concern",
			concern,
			"component",
			component,
			"path",
			path,
			"err",
			err,
		)

		return nil, databaseAvailabilityUnreadable
	}

	database, err := cursorstore.OpenReadOnlyDatabase(ctx, path)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.open_db_failed",
			"concern",
			concern,
			"component",
			component,
			"path",
			path,
			"err",
			err,
		)

		return nil, databaseAvailabilityUnreadable
	}

	return database, databaseAvailabilityOpen
}
