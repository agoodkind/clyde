package capture

import (
	"context"
	"log/slog"
	"path/filepath"
	"time"
)

// Summary identifies a committed exchange without its headers or bodies.
type Summary struct {
	ID        int64
	Timestamp time.Time
	Client    string
	Method    string
	Host      string
	Path      string
	Status    int
	Duration  time.Duration
}

func (r Record) summary(id int64) Summary {
	return Summary{
		ID:        id,
		Timestamp: r.Timestamp,
		Client:    r.Client,
		Method:    r.Method,
		Host:      r.Host,
		Path:      r.Path,
		Status:    r.Status,
		Duration:  r.Duration,
	}
}

// OpenOneOff prepares a single capture.db in a private directory for one run.
//
// StartWriter opens the database. The writer calls committed after each
// successful exchange transaction, even while draining on shutdown.
//
//	<dir>/capture.db
func OpenOneOff(
	ctx context.Context,
	dir string,
	maxBodyBytes int,
	log *slog.Logger,
	committed func(Summary),
) (*Store, error) {
	var cfg Config
	cfg.Dir = dir
	cfg.MaxBodyBytes = maxBodyBytes

	store, err := Open(ctx, cfg, log)
	if err != nil {
		return nil, err
	}

	store.fixedPath = filepath.Join(dir, "capture.db")
	store.committed = committed

	return store, nil
}
