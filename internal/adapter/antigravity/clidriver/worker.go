package clidriver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

// Closing a session leaves its database in the worker profile. Recycle
// the worker between requests to bound the number of retired databases.
const rotationLimit = 256

var errStorageOverride = errors.New(
	"remove app_data_dir and storage overrides from adapter.antigravity.cli to use private worker directories",
)

type agyWorker struct {
	*ACPClient

	process *clitransport.ManagedProcess
	storage *clitransport.Storage
	opened  atomic.Int64
}

func validateStorage(cfg config.AdapterCLITransportConfig) error {
	if cfg.AppDataDir != "" {
		return errStorageOverride
	}

	reserved := []string{
		"app-data-dir",
		"gemini-dir",
		"cli-dir-name",
		"cli-log-file",
		"log-file",
		"login",
	}

	for _, arg := range cfg.Args {
		name, _, _ := strings.Cut(arg, "=")
		if slices.Contains(reserved, strings.ReplaceAll(strings.TrimLeft(name, "-"), "_", "-")) {
			return errStorageOverride
		}
	}

	return nil
}

func (w *agyWorker) Close() error {
	err := w.ACPClient.Close()
	if w.process != nil {
		err = errors.Join(err, w.process.Close("antigravity.cli.closed"))
	}

	if failure := w.storage.Close(); failure != nil {
		slog.Warn("antigravity.cli.storage_close_failed", "err", failure)
		err = errors.Join(err, failure)
	}

	return err
}

func (d *Driver) workerFactory(context.Context) (clitransport.WorkerFactory[*agyWorker], error) {
	return clitransport.WorkerFactory[*agyWorker]{
		Identity: "",
		Start: func(ctx context.Context) (*agyWorker, error) {
			worker, err := d.spawn(ctx)
			if err != nil {
				return nil, cliUnavailableError("start agy acp worker", err)
			}

			return worker, nil
		},
	}, nil
}

func (d *Driver) spawn(ctx context.Context) (*agyWorker, error) {
	var worker agyWorker
	var err error
	if d.spawnClient != nil {
		worker.ACPClient, err = d.spawnClient(ctx)
	} else {
		err = d.launch(ctx, &worker)
	}

	if err != nil {
		d.log.WarnContext(ctx, "antigravity.cli.worker_start_failed", "err", err)

		return nil, fmt.Errorf("start isolated agy worker: %w", err)
	}

	// session/new checks the existing login. Calling authenticate starts an
	// interactive sign-in when the worker cannot access that login.
	if err := worker.Initialize(ctx); err != nil {
		d.log.WarnContext(ctx, "antigravity.cli.init_failed", "error_type", fmt.Sprintf("%T", err))

		return nil, errors.Join(fmt.Errorf("initialize agy acp: %w", err), worker.Close())
	}

	return &worker, nil
}

func (d *Driver) launch(ctx context.Context, worker *agyWorker) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("locate agy home: %w", err)
	}

	storage, err := clitransport.NewStorage()
	if err != nil {
		d.log.WarnContext(ctx, "antigravity.cli.storage_failed", "err", err)

		return fmt.Errorf("reserve agy storage: %w", err)
	}

	// agy resolves app-data-dir relative to the Gemini home. Preserve
	// the normal sign-in while directing the session files elsewhere.
	dir, err := filepath.Rel(filepath.Join(home, ".gemini"), storage.Path())
	if err != nil {
		return errors.Join(err, storage.Close())
	}

	args := []string{"acp", "--stdio", "--app-data-dir", dir}
	proc, err := d.supervisor.Spawn(
		ctx,
		clitransport.ProcessSpec{
			Provider: resolver.ProviderAntigravity.String(),
			Binary:   d.cfg.CLI.ResolvedBinary(acpDefaultBinary),
			Args:     append(args, d.cfg.CLI.Args...),
			Env:      nil,
			Dir:      "",
		},
	)
	if err != nil {
		return errors.Join(err, storage.Close())
	}

	worker.process = proc
	worker.storage = storage
	worker.ACPClient = NewACPClient(proc.Stdin(), proc.Stdout())

	return nil
}
