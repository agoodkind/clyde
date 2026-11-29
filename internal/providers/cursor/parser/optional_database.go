package parser

import (
	"context"
	"database/sql"
	"log/slog"
	"os"

	cursorstore "goodkind.io/clyde/internal/providers/cursor/store"
)

// databaseAvailability says what happened when Clyde tried to open one of
// Cursor's databases.
//
// The two failures are not the same answer and must not share one. A
// database that is not there was read successfully as absent, so its store
// contains nothing. A database that is there and would not open was not
// read, so its store may contain exactly what the caller was looking for.
// Cursor's default data root is returned whether or not it exists, so on a
// machine where Cursor was never installed the first case is the ordinary
// one.
type databaseAvailability uint8

const (
	// databaseAvailabilityOpen means the database is open and the handle is usable.
	databaseAvailabilityOpen databaseAvailability = iota
	// databaseAvailabilityAbsent means the database is not there.
	databaseAvailabilityAbsent
	// databaseAvailabilityUnreadable means the database is there and would not
	// open, which is what a locked or permission-denied store looks like.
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
