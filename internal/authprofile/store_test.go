package authprofile_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"goodkind.io/clyde/internal/authprofile"
)

func TestStoreWriteReadListAndDelete(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	store, err := authprofile.NewStore(stateDir, "antigravity")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	if store.Provider() != "antigravity" {
		t.Fatalf("Provider() = %q, want antigravity", store.Provider())
	}

	if data, found, err := store.Read("work"); err != nil || found || data != nil {
		t.Fatalf("Read absent = (%q, %v, %v), want (nil, false, nil)", data, found, err)
	}

	if listed, err := store.List(); err != nil || len(listed) != 0 {
		t.Fatalf("List absent = (%v, %v), want empty", listed, err)
	}

	workPayload := []byte(`{"email":"work@example.com"}`)
	workPath, err := store.Write("work", workPayload)
	if err != nil {
		t.Fatalf("Write work: %v", err)
	}

	info, err := os.Stat(workPath)
	if err != nil {
		t.Fatalf("Stat workPath: %v", err)
	}

	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("file mode = %o, want 0600", mode)
	}

	dirInfo, err := os.Stat(store.Dir())
	if err != nil {
		t.Fatalf("Stat Dir: %v", err)
	}

	if mode := dirInfo.Mode().Perm(); mode != 0o700 {
		t.Fatalf("dir mode = %o, want 0700", mode)
	}

	if _, err := store.Write(
		authprofile.DefaultProfile,
		[]byte(`{"email":"default@example.com"}`),
	); err != nil {
		t.Fatalf("Write default: %v", err)
	}

	hiddenFile := filepath.Join(store.Dir(), ".profile-work-temp.json")
	if err := os.WriteFile(hiddenFile, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("WriteFile hidden: %v", err)
	}

	gotBytes, found, err := store.Read("work")
	if err != nil || !found || !bytes.Equal(gotBytes, workPayload) {
		t.Fatalf("Read work = (%q, %v, %v), want %q", gotBytes, found, err, workPayload)
	}

	profiles, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	wantProfiles := []authprofile.ProfileID{authprofile.DefaultProfile, "work"}
	if !slices.Equal(profiles, wantProfiles) {
		t.Fatalf("List() = %v, want %v", profiles, wantProfiles)
	}

	deleted, err := store.Delete("work")
	if err != nil || !deleted {
		t.Fatalf("Delete work = (%v, %v), want (true, nil)", deleted, err)
	}

	deletedAgain, err := store.Delete("work")
	if err != nil || deletedAgain {
		t.Fatalf("Delete absent = (%v, %v), want (false, nil)", deletedAgain, err)
	}
}

func TestStoreRejectsInvalidInputs(t *testing.T) {
	t.Parallel()

	if _, err := authprofile.NewStore("", "antigravity"); !errors.Is(
		err,
		authprofile.ErrEmptyStateDir,
	) {
		t.Fatalf("NewStore empty dir = %v, want ErrEmptyStateDir", err)
	}

	if _, err := authprofile.NewStore(t.TempDir(), "../bad"); !errors.Is(
		err,
		authprofile.ErrInvalidProviderKey,
	) {
		t.Fatalf("NewStore invalid provider = %v, want ErrInvalidProviderKey", err)
	}

	store, err := authprofile.NewStore(t.TempDir(), "antigravity")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	if _, err := store.Write("work", nil); !errors.Is(err, authprofile.ErrEmptyPayload) {
		t.Fatalf("Write empty payload = %v, want ErrEmptyPayload", err)
	}

	if _, err := store.Path("../escape"); !errors.Is(err, authprofile.ErrInvalidProfileID) {
		t.Fatalf("Path traversal = %v, want ErrInvalidProfileID", err)
	}
}
