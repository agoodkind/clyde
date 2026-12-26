package clitransport

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"goodkind.io/clyde/internal/config"
)

const (
	runtimeDirectoryEnv = "XDG_RUNTIME_DIR"
	sharedWriteBits     = 0o022
	storageDirectory    = "cli-workers"
	workerPrefix        = "worker-"
	leaseSuffix         = ".lock"
	privateDirectory    = 0o700
	privateFile         = 0o600
)

var (
	errStorageRoot = errors.New(
		"CLI storage requires a private directory owned by the current user",
	)
	errStorageChanged = errors.New("CLI storage ownership changed")
)

// Storage reserves a private working directory until the worker exits.
type Storage struct {
	path  string
	close func() error
}

// NewStorage reserves a working directory for one CLI worker.
//
// A new daemon can start workers while the previous generation drains.
// Each owner locks its lease before publishing the directory.
//
// Example error when other users can write to the storage root
//
//	"CLI storage requires a private directory owned by the current user"
func NewStorage() (*Storage, error) {
	root, err := openStorageRoot()
	if err != nil {
		slog.Warn("clitransport.storage.open_failed", "err", err)

		return nil, err
	}

	if err := recoverStorage(root); err != nil {
		return nil, errors.Join(err, root.Close())
	}

	name := workerPrefix + rand.Text()
	lease, err := root.OpenFile(name+leaseSuffix, os.O_CREATE|os.O_EXCL|os.O_RDWR, privateFile)
	if err != nil {
		return nil, errors.Join(storageError("create lease", err), root.Close())
	}

	if err := createStorage(root, name, lease); err != nil {
		return nil, errors.Join(err, root.Remove(name+leaseSuffix), lease.Close(), root.Close())
	}

	return &Storage{
		path: filepath.Join(root.Name(), name),
		close: sync.OnceValue(func() error {
			return errors.Join(removeStorage(root, name, lease), lease.Close(), root.Close())
		}),
	}, nil
}

// Path returns the worker's private directory.
//
// The worker can use this path until Close removes it.
//
// Example path
//
//	/run/user/1000/clyde/cli-workers/worker-EXAMPLE
func (s *Storage) Path() string { return s.path }

// Close removes the worker's files before releasing its lock.
//
// Multiple callers share the same cleanup result.
//
// Example error when another process replaces the directory
//
//	CLI storage ownership changed
func (s *Storage) Close() error {
	if s == nil || s.close == nil {
		return nil
	}

	return s.close()
}

func storageError(operation string, err error) error {
	// A concurrent close can remove a worker during recovery.
	if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("clitransport.storage.failed", "operation", operation, "err", err)
	}

	return fmt.Errorf("CLI worker storage: %s: %w", operation, err)
}

// On Linux the default runtime path can depend on TMPDIR, which the caller
// can point at a directory that a different application scans for history.
func openStorageRoot() (*os.Root, error) {
	base := config.GlobalCacheDir()
	if strings.TrimSpace(os.Getenv(runtimeDirectoryEnv)) != "" {
		base = config.RuntimeDir()
	}

	if !filepath.IsAbs(base) {
		return nil, errStorageRoot
	}

	if err := os.MkdirAll(base, privateDirectory); err != nil {
		return nil, storageError("create base directory", err)
	}

	info, err := os.Lstat(base)
	if err != nil {
		return nil, storageError("inspect base directory", err)
	}

	if !ownedDirectory(info) || info.Mode().Perm()&sharedWriteBits != 0 {
		return nil, errStorageRoot
	}

	path := filepath.Join(base, storageDirectory)
	if err := os.Mkdir(path, privateDirectory); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, storageError("create root", err)
	}

	info, err = os.Lstat(path)
	if err != nil {
		return nil, storageError("inspect root", err)
	}

	if !ownedDirectory(info) || info.Mode().Perm() != privateDirectory {
		return nil, errStorageRoot
	}

	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, storageError("open root", err)
	}

	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()

		return nil, storageError("verify open root", err)
	}

	if !os.SameFile(info, opened) {
		_ = root.Close()

		return nil, errStorageRoot
	}

	return root, nil
}

func ownedDirectory(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)

	return ok && info.IsDir() && int(stat.Uid) == os.Geteuid()
}

func createStorage(root *os.Root, name string, lease *os.File) error {
	if err := syscall.Flock(int(lease.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return storageError("lock new lease", err)
	}

	if err := root.Mkdir(name, privateDirectory); err != nil {
		return storageError("create directory", err)
	}

	record, err := storageRecord(root, name)
	if err == nil {
		_, err = lease.WriteString(record)
	}

	if err != nil {
		slog.Warn("clitransport.storage.record_failed", "err", err)

		return errors.Join(err, root.Remove(name))
	}

	return nil
}

func storageRecord(root *os.Root, name string) (string, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return "", storageError("inspect directory", err)
	}

	if !ownedDirectory(info) || info.Mode().Perm() != privateDirectory {
		return "", errStorageChanged
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errStorageChanged
	}

	return fmt.Sprintf("clyde/%s/%d/%d", name, stat.Dev, stat.Ino), nil
}

func recoverStorage(root *os.Root) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return storageError("list directories", err)
	}

	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), workerPrefix) {
			continue
		}

		err := recoverWorker(root, entry.Name())
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errStorageChanged) {
			return err
		}
	}

	return nil
}

func recoverWorker(root *os.Root, name string) error {
	info, err := root.Lstat(name + leaseSuffix)
	if err != nil {
		return storageError("inspect lease", err)
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != privateFile ||
		int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 {
		return nil
	}

	// Lock the same descriptor we inspect. A pathname-based lock would
	// reopen the file and could create a marker for an unrelated directory.
	lease, err := root.OpenFile(name+leaseSuffix, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return storageError("open lease for recovery", err)
	}

	defer func() { _ = lease.Close() }()

	if err := syscall.Flock(int(lease.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil
		}

		return storageError("lock lease for recovery", err)
	}

	return removeStorage(root, name, lease)
}

func removeStorage(root *os.Root, name string, lease *os.File) error {
	held, err := lease.Stat()
	if err != nil {
		return storageError("inspect open lease", err)
	}

	current, err := root.Lstat(name + leaseSuffix)
	if err != nil {
		return storageError("verify lease path", err)
	}

	if !os.SameFile(held, current) {
		return errStorageChanged
	}

	record, err := storageRecord(root, name)
	if err != nil {
		return err
	}

	if held.Size() != int64(len(record)) {
		return errStorageChanged
	}

	data := make([]byte, len(record))
	if _, err := lease.ReadAt(data, 0); err != nil {
		return storageError("read lease", err)
	}

	if string(data) != record {
		return errStorageChanged
	}

	if err := root.RemoveAll(name); err != nil {
		return storageError("remove directory", err)
	}

	if err := root.Remove(name + leaseSuffix); err != nil {
		return storageError("remove lease", err)
	}

	return nil
}
