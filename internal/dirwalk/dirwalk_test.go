package dirwalk

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func matchTranscript(name string) bool { return strings.HasSuffix(name, ".jsonl") }

// visitedEntry is what a caller can observe in one call of its walk function.
type visitedEntry struct {
	Path       string
	Kind       fs.FileMode
	Size       int64
	Mtime      time.Time
	Permission bool
	Missing    bool
	Failed     bool
}

// recordVisits returns a walk function that ignores errors and rejected files.
func recordVisits(visits *[]visitedEntry) fs.WalkDirFunc {
	return func(path string, entry fs.DirEntry, walkErr error) error {
		visit := visitedEntry{
			Path:       path,
			Permission: errors.Is(walkErr, fs.ErrPermission),
			Missing:    errors.Is(walkErr, fs.ErrNotExist),
			Failed:     walkErr != nil,
		}

		if entry != nil {
			if !entry.IsDir() && !matchTranscript(entry.Name()) {
				return nil
			}

			visit.Kind = entry.Type()

			if info, err := entry.Info(); err == nil && !entry.IsDir() {
				visit.Size = info.Size()
				visit.Mtime = info.ModTime()
			}
		}

		*visits = append(*visits, visit)

		return nil
	}
}

// walkFixture compares each cached walk with filepath.WalkDir and counts the
// directories that the cache read.
type walkFixture struct {
	t     *testing.T
	root  string
	cache *Cache
	reads int
}

func newWalkFixture(t *testing.T) *walkFixture {
	t.Helper()

	fixture := &walkFixture{t: t, root: t.TempDir(), cache: New(matchTranscript), reads: 0}
	fixture.cache.readDirectory = func(path string) ([]fs.DirEntry, error) {
		fixture.reads++

		return os.ReadDir(path)
	}

	// Every fixture directory is old enough at this clock.
	fixture.cache.now = func() time.Time { return time.Now().Add(time.Hour) }

	return fixture
}

func (fixture *walkFixture) path(parts ...string) string {
	return filepath.Join(append([]string{fixture.root}, parts...)...)
}

func (fixture *walkFixture) write(content string, parts ...string) {
	fixture.t.Helper()

	path := fixture.path(parts...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fixture.t.Fatalf("create directory: %v", err)
	}

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		fixture.t.Fatalf("write file: %v", err)
	}
}

func (fixture *walkFixture) must(err error) {
	fixture.t.Helper()

	if err != nil {
		fixture.t.Fatalf("change fixture: %v", err)
	}
}

func (fixture *walkFixture) assertWalk(step string, wantReads int) []visitedEntry {
	fixture.t.Helper()

	var want []visitedEntry
	if err := filepath.WalkDir(fixture.root, recordVisits(&want)); err != nil {
		fixture.t.Fatalf("%s: reference walk: %v", step, err)
	}

	fixture.reads = 0

	var got []visitedEntry

	pass := fixture.cache.Begin()
	if err := pass.WalkDir(fixture.root, recordVisits(&got)); err != nil {
		fixture.t.Fatalf("%s: cached walk: %v", step, err)
	}

	pass.Commit()

	if !reflect.DeepEqual(got, want) {
		fixture.t.Fatalf("%s: visits = %+v, want %+v", step, got, want)
	}

	if fixture.reads != wantReads {
		fixture.t.Fatalf("%s: directory reads = %d, want %d", step, fixture.reads, wantReads)
	}

	return got
}

func TestWalkMatchesWalkDirAfterEachChange(t *testing.T) {
	t.Parallel()

	fixture := newWalkFixture(t)
	fixture.write("one", "a", "one.jsonl")
	fixture.write("two", "a", "two.jsonl")
	fixture.write("ignored", "a", "notes.txt")
	fixture.write("deep", "a", "sub", "deep.jsonl")
	// The names a.jsonl and a sort on different sides of the directory a/.
	fixture.write("top", "a.jsonl")
	fixture.write("other", "b", "other.jsonl")

	fixture.assertWalk("first walk", 4)
	fixture.assertWalk("unchanged tree", 0)

	fixture.write("three", "a", "three.jsonl")
	fixture.assertWalk("create", 1)

	fixture.must(os.Remove(fixture.path("a", "two.jsonl")))
	fixture.assertWalk("delete", 1)

	fixture.must(os.Rename(fixture.path("a", "one.jsonl"), fixture.path("b", "moved.jsonl")))
	fixture.assertWalk("rename between directories", 2)

	fixture.write("a longer body", "a", "sub", "deep.jsonl")
	fixture.assertWalk("append", 0)

	fixture.write("replacement", "a", "replacement.tmp")
	fixture.must(os.Rename(fixture.path("a", "replacement.tmp"), fixture.path("a", "three.jsonl")))
	fixture.assertWalk("replace by rename", 1)

	fixture.write("nested", "a", "sub", "x", "y", "nested.jsonl")
	fixture.assertWalk("nested creation", 3)

	fixture.must(os.Remove(fixture.path("a.jsonl")))
	fixture.write("inside", "a.jsonl", "inside.jsonl")
	fixture.assertWalk("directory in place of a file", 2)

	fixture.must(os.RemoveAll(fixture.path("a")))
	fixture.assertWalk("removed tree", 1)

	if stored := len(fixture.cache.listings); stored != 3 {
		t.Fatalf("stored listings = %d, want 3 after the removal", stored)
	}

	fixture.must(os.RemoveAll(fixture.root))
	fixture.assertWalk("missing root", 0)

	if stored := len(fixture.cache.listings); stored != 0 {
		t.Fatalf("stored listings = %d, want 0 for a missing root", stored)
	}
}

func TestWalkDoesNotFollowSymbolicLinks(t *testing.T) {
	t.Parallel()

	fixture := newWalkFixture(t)
	outside := t.TempDir()
	fixture.must(os.WriteFile(filepath.Join(outside, "outside.jsonl"), []byte("x"), 0o600))
	fixture.write("target", "target.jsonl")
	fixture.must(os.Symlink(outside, fixture.path("linked-directory")))
	fixture.must(os.Symlink(outside, fixture.path("linked-directory.jsonl")))
	fixture.must(os.Symlink(fixture.path("target.jsonl"), fixture.path("linked-file.jsonl")))
	fixture.must(os.Symlink(fixture.path("absent"), fixture.path("dangling.jsonl")))

	visits := fixture.assertWalk("links", 1)
	if len(visits) != 5 {
		t.Fatalf("visits = %+v, want the root, one file, and three links", visits)
	}

	fixture.assertWalk("unchanged links", 0)

	link := filepath.Join(t.TempDir(), "root-link")
	fixture.must(os.Symlink(fixture.root, link))

	fixture.root = link
	fixture.assertWalk("linked root", 0)
}

func TestWalkReportsAnUnreadableDirectoryOnEveryPass(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("the superuser can read every directory")
	}

	fixture := newWalkFixture(t)
	fixture.write("one", "locked", "one.jsonl")
	fixture.assertWalk("readable", 2)

	locked := fixture.path("locked")
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	// The mode change does not change the modification time. A directory with
	// only execute permission still permits lstat of its files.
	for _, mode := range []fs.FileMode{0o000, 0o311} {
		fixture.must(os.Chmod(locked, mode))
		fixture.assertWalk("unreadable", 1)
		visits := fixture.assertWalk("still unreadable", 1)

		if last := visits[len(visits)-1]; !last.Permission {
			t.Fatalf("last visit = %+v, want a permission error", last)
		}
	}

	fixture.must(os.Chmod(locked, 0o755))
	fixture.assertWalk("readable again", 1)
	fixture.assertWalk("unchanged", 0)
}

func TestWalkDetectsAnotherDirectoryWithAnEqualTime(t *testing.T) {
	t.Parallel()

	fixture := newWalkFixture(t)
	fixture.write("old", "current", "old.jsonl")
	fixture.write("new", "next", "new.jsonl")

	changed := time.Date(2026, time.May, 2, 12, 0, 0, 0, time.UTC)
	fixture.must(os.Chtimes(fixture.path("current"), changed, changed))
	fixture.must(os.Chtimes(fixture.path("next"), changed, changed))
	fixture.assertWalk("first walk", 3)

	fixture.must(os.Rename(fixture.path("current"), fixture.path("previous")))
	fixture.must(os.Rename(fixture.path("next"), fixture.path("current")))
	fixture.assertWalk("replaced directory", 3)
}

// TestWalkReadsARecentlyChangedDirectoryAgain covers a file system that gives
// a change after the listing an equal modification time.
func TestWalkReadsARecentlyChangedDirectoryAgain(t *testing.T) {
	t.Parallel()

	fixture := newWalkFixture(t)
	fixture.write("one", "one.jsonl")

	changed := time.Date(2026, time.May, 2, 12, 0, 0, 0, time.UTC)
	fixture.must(os.Chtimes(fixture.root, changed, changed))

	now := changed.Add(settledAge - time.Nanosecond)
	fixture.cache.now = func() time.Time { return now }

	fixture.assertWalk("recent change", 1)

	fixture.must(os.Rename(fixture.path("one.jsonl"), fixture.path("two.jsonl")))
	fixture.must(os.Chtimes(fixture.root, changed, changed))
	fixture.assertWalk("change with an equal time", 1)

	now = changed.Add(settledAge)
	fixture.assertWalk("first listing after the settled age", 1)
	fixture.assertWalk("settled", 0)

	// A modification time after the current time never counts as settled.
	future := now.Add(time.Hour)
	fixture.must(os.Chtimes(fixture.root, future, future))
	fixture.assertWalk("future time", 1)
	fixture.assertWalk("future time again", 1)
}

func TestWalkHandlesSkipResultsLikeWalkDir(t *testing.T) {
	t.Parallel()

	fixture := newWalkFixture(t)

	for _, name := range []string{"a", "b", "c"} {
		fixture.write("1", name, "1.jsonl")
		fixture.write("2", name, "2.jsonl")
	}

	errStop := errors.New("stop")

	for _, result := range []error{fs.SkipDir, fs.SkipAll, errStop} {
		for _, target := range []string{"", "b", filepath.Join("b", "1.jsonl")} {
			collect := func(paths *[]string) fs.WalkDirFunc {
				return func(path string, _ fs.DirEntry, _ error) error {
					*paths = append(*paths, path)
					if path == fixture.path(target) {
						return result
					}

					return nil
				}
			}

			var want, got []string

			wantErr := filepath.WalkDir(fixture.root, collect(&want))
			gotErr := fixture.cache.Begin().WalkDir(fixture.root, collect(&got))
			if !reflect.DeepEqual(got, want) || !errors.Is(gotErr, wantErr) {
				t.Fatalf(
					"%v at %q: visits = %q with error %v, want %q with error %v",
					result,
					target,
					got,
					gotErr,
					want,
					wantErr,
				)
			}
		}
	}
}

func TestConcurrentPassesShareOneCache(t *testing.T) {
	t.Parallel()

	fixture := newWalkFixture(t)
	fixture.write("one", "a", "one.jsonl")
	fixture.write("two", "b", "two.jsonl")

	fixture.cache.readDirectory = os.ReadDir

	var want []visitedEntry
	fixture.must(filepath.WalkDir(fixture.root, recordVisits(&want)))

	var walks sync.WaitGroup

	for range 8 {
		walks.Go(func() {
			var got []visitedEntry

			pass := fixture.cache.Begin()
			if err := pass.WalkDir(fixture.root, recordVisits(&got)); err != nil {
				t.Errorf("concurrent walk: %v", err)
			}

			pass.Commit()

			if !reflect.DeepEqual(got, want) {
				t.Errorf("concurrent visits = %+v, want %+v", got, want)
			}
		})
	}

	walks.Wait()
}
