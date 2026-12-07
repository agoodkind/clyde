package capture

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
)

const (
	walFileSuffix     = "-wal"
	shmFileSuffix     = "-shm"
	journalFileSuffix = "-journal"
	mainFileSuffix    = ""
)

var databaseFileSuffixes = []string{walFileSuffix, shmFileSuffix, mainFileSuffix}

var legacyDatabaseFileSuffixes = []string{
	walFileSuffix,
	shmFileSuffix,
	journalFileSuffix,
	mainFileSuffix,
}

type databaseFileRemoveError struct {
	path  string
	cause error
}

func (e *databaseFileRemoveError) Error() string {
	return "capture: remove " + e.path + ": " + e.cause.Error()
}

func (e *databaseFileRemoveError) Unwrap() error {
	return e.cause
}

func removeDatabaseFiles(
	ctx context.Context,
	path string,
	suffixes []string,
	log *slog.Logger,
) (string, error) {
	for _, suffix := range suffixes {
		filePath := path + suffix
		err := os.Remove(filePath)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return filePath, &databaseFileRemoveError{path: filePath, cause: err}
		}

		log.DebugContext(ctx, "mitm.capture.database_file_removed", "path", filePath)
	}

	return "", nil
}
