package clitransport

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func workerStorage(t *testing.T) *Storage {
	t.Helper()

	store, err := NewStorage()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})

	return store
}

func TestStorageIgnoresTemporaryDirectory(t *testing.T) {
	cache := t.TempDir()
	discovery := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("TMPDIR", discovery)
	store := workerStorage(t)
	info, err := os.Lstat(store.Path())
	if err != nil {
		t.Fatal(err)
	}

	if !info.IsDir() || info.Mode().Perm() != 0o700 || filepath.Dir(store.Path()) !=
		filepath.Join(cache, "clyde", "cli-workers") {
		t.Fatalf("worker path %q has mode %v", store.Path(), info.Mode())
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Lstat(store.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker directory after close: %v", err)
	}
}

func TestStorageRecoversOnlyAbandonedWorkers(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	active := workerStorage(t)
	root, err := openStorageRoot()
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	// Dropping the descriptor without removing the directory simulates
	// the kernel releasing a lease after abrupt process termination.
	const abandoned = "worker-abandoned"
	lease, err := root.OpenFile(abandoned+leaseSuffix, os.O_CREATE|os.O_EXCL|os.O_RDWR, privateFile)
	if err != nil {
		t.Fatal(err)
	}

	if err := createStorage(root, abandoned, lease); err != nil {
		t.Fatal(err)
	}

	if err := root.WriteFile(abandoned+"/history", []byte("test"), privateFile); err != nil {
		t.Fatal(err)
	}

	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}

	const unrelated = "worker-unrelated"
	if err := root.Mkdir(unrelated, privateDirectory); err != nil {
		t.Fatal(err)
	}

	if err := root.WriteFile(unrelated+leaseSuffix, []byte("other"), privateFile); err != nil {
		t.Fatal(err)
	}

	const linked = "worker-link"
	if err := root.Symlink(unrelated, linked); err != nil {
		t.Fatal(err)
	}

	if err := root.Symlink("../"+unrelated, abandoned+"/link"); err != nil {
		t.Fatal(err)
	}

	workerStorage(t)

	for _, path := range []string{abandoned, abandoned + leaseSuffix} {
		if _, err := root.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("abandoned path %q survived: %v", path, err)
		}
	}

	preserved := []string{filepath.Base(active.Path()), unrelated, linked, unrelated + leaseSuffix}
	for _, path := range preserved {
		if _, err := root.Lstat(path); err != nil {
			t.Fatalf("lost %q: %v", path, err)
		}
	}
}

func TestStorageSkipsReplacedLease(t *testing.T) {
	t.Setenv(runtimeDirectoryEnv, t.TempDir())
	store, err := NewStorage()
	if err != nil {
		t.Fatal(err)
	}

	lease := store.Path() + leaseSuffix
	if err := os.Rename(lease, lease+".original"); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(lease+".original", lease); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); !errors.Is(err, errStorageChanged) {
		t.Fatalf("close error = %v", err)
	}

	workerStorage(t)

	if _, err := os.Lstat(store.Path()); err != nil {
		t.Fatalf("removed directory after replacing its lease: %v", err)
	}
}

func TestStorageRejectsReplacedWorker(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	store, err := NewStorage()
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(store.Path(), store.Path()+".old"); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(store.Path(), privateDirectory); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); !errors.Is(err, errStorageChanged) {
		t.Fatalf("close error = %v", err)
	}

	workerStorage(t)
	if _, err := os.Stat(store.Path()); err != nil {
		t.Fatalf("deleted replacement: %v", err)
	}
}

func TestStorageProtectsConcurrentWorkers(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	var group sync.WaitGroup

	for range 8 {
		group.Go(func() {
			store, err := NewStorage()
			if err != nil {
				t.Error(err)

				return
			}

			if err := store.Close(); err != nil {
				t.Error(err)
			}
		})
	}

	group.Wait()
}

func TestStorageRejectsLinkedRoot(t *testing.T) {
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	base := filepath.Join(runtime, "clyde")
	if err := os.Mkdir(base, privateDirectory); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(t.TempDir(), filepath.Join(base, storageDirectory)); err != nil {
		t.Fatal(err)
	}

	if _, err := NewStorage(); !errors.Is(err, errStorageRoot) {
		t.Fatalf("linked storage error = %v", err)
	}
}
