package files_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"goodkind.io/clyde/internal/adapter/files"
)

func TestSharedFilesExpireAcrossStoreInstances(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			store := files.Store{Dir: t.TempDir()}
			ctx := t.Context()
			upload := files.Upload{
				Filename: "../original.pdf",
				Purpose:  "user_data",
				MIMEType: "application/pdf",
				TTL:      time.Hour,
			}
			first, err := store.Save(ctx, upload, strings.NewReader("first"))
			if err != nil {
				t.Fatal(err)
			}

			upload.TTL = 0
			second, err := store.Save(ctx, upload, strings.NewReader("second"))
			if err != nil {
				t.Fatal(err)
			}

			for _, name := range []string{first.ID, second.ID, "index.db"} {
				info, statErr := os.Stat(filepath.Join(store.Dir, name))
				if statErr != nil {
					t.Fatal(statErr)
				}

				if mode := info.Mode().Perm(); mode != 0o600 {
					t.Fatalf("file permissions = %o", mode)
				}
			}

			other := files.Store{Dir: store.Dir}
			page, more, err := other.List(ctx, files.Query{Limit: 1, Ascending: true})
			if err != nil || len(page) != 1 || !more || page[0].ID != first.ID {
				t.Fatalf("first page %v more=%v err=%v", page, more, err)
			}

			page, more, err = other.List(
				ctx,
				files.Query{Limit: 1, Ascending: true, After: first.ID},
			)
			if err != nil || len(page) != 1 || more || page[0].ID != second.ID {
				t.Fatalf("next page %v more=%v err=%v", page, more, err)
			}

			<-time.After(time.Hour)
			_, _, err = other.List(ctx, files.Query{Limit: 1, Ascending: true, After: first.ID})
			if !errors.Is(err, files.ErrCursor) {
				t.Fatalf("expired cursor with a current file returned %v", err)
			}

			if _, _, err = other.Resolve(ctx, first.ID); !errors.Is(err, files.ErrNotFound) {
				t.Fatalf("expired file = %v", err)
			}

			if _, err = os.Stat(
				filepath.Join(store.Dir, first.ID),
			); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expired bytes = %v", err)
			}

			meta, reader, err := other.Resolve(ctx, second.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			body, err := io.ReadAll(reader)
			if err != nil || string(body) != "second" || meta.MIMEType != "application/pdf" {
				t.Fatalf("read=%q metadata=%+v error=%v", body, meta, err)
			}
		},
	)
}

func TestDeleteRetriesFailedRemoval(t *testing.T) {
	ctx := t.Context()
	store := files.Store{Dir: t.TempDir()}
	upload := files.Upload{Filename: "report", Purpose: "user_data"}
	file, err := store.Save(ctx, upload, strings.NewReader("contents"))
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(store.Dir, file.ID)
	restore := blockRemoval(t, path)

	if err = store.Delete(ctx, file.ID); err == nil {
		t.Fatal("deletion succeeded despite a blocked removal")
	}

	restore()
	if err = store.Delete(ctx, file.ID); err != nil {
		t.Fatalf("could not retry deletion: %v", err)
	}

	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("content after deletion: %v", err)
	}
}

func TestDeleteIgnoresUnrelatedExpiredFile(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			ctx := t.Context()
			store := files.Store{Dir: t.TempDir()}
			upload := files.Upload{Filename: "report", Purpose: "user_data"}
			target, err := store.Save(ctx, upload, strings.NewReader("target"))
			if err != nil {
				t.Fatal(err)
			}

			upload.TTL = time.Hour
			old, err := store.Save(ctx, upload, strings.NewReader("expired"))
			if err != nil {
				t.Fatal(err)
			}

			<-time.After(time.Hour)
			path := filepath.Join(store.Dir, old.ID)
			restore := blockRemoval(t, path)
			if err = store.Delete(ctx, target.ID); err != nil {
				t.Fatalf("unrelated expired file prevented deletion: %v", err)
			}

			query := files.Query{Limit: 1}
			if _, _, err = store.List(ctx, query); err == nil {
				t.Fatal("listing ignored failed expiration")
			}

			restore()
			page, _, err := store.List(ctx, query)
			if err != nil || len(page) != 0 {
				t.Fatalf("retry returned %v, %v", page, err)
			}

			if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expired content after retry: %v", err)
			}
		},
	)
}

func blockRemoval(t *testing.T, path string) func() {
	t.Helper()
	saved := path + ".original"
	if err := os.Rename(path, saved); err != nil {
		t.Fatal(err)
	}

	// A nonempty directory makes removal fail even under a privileged account.
	if err := os.MkdirAll(filepath.Join(path, "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}

	return func() {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}

		if err := os.Rename(saved, path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFileStoreRejectsInvalidIDsAndExpiry(t *testing.T) {
	ctx := t.Context()
	store := files.Store{Dir: t.TempDir()}

	for _, id := range []string{"../index.db", "file-clyde-../../outside", "file-unknown", ""} {
		if _, _, err := store.Resolve(ctx, id); !errors.Is(err, files.ErrNotFound) {
			t.Fatalf("resolve %q = %v", id, err)
		}

		if err := store.Delete(ctx, id); !errors.Is(err, files.ErrNotFound) {
			t.Fatalf("delete %q = %v", id, err)
		}
	}

	upload := files.Upload{Filename: "test", Purpose: "user_data", TTL: time.Second}
	if _, err := store.Save(ctx, upload, strings.NewReader("test")); !errors.Is(
		err,
		files.ErrInvalid,
	) {
		t.Fatalf("invalid expiration = %v", err)
	}
}
