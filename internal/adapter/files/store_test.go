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
