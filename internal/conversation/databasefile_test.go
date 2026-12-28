package conversation

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/util"
)

const killedWriterPathVariable = "CLYDE_TEST_KILLED_WRITER_PATH"

// damages lists changes that make a database unreadable.
var damages = map[string]func(t *testing.T, path string){
	"overwritten": func(t *testing.T, path string) {
		t.Helper()
		writeFixtureFile(t, path, []byte(strings.Repeat("not a database ", 1000)))
	},
	"truncated": func(t *testing.T, path string) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		if err := os.Truncate(path, info.Size()/2+100); err != nil {
			t.Fatal(err)
		}
	},
	"unsupported version": func(t *testing.T, path string) {
		t.Helper()
		if _, err := openRowVerifier(t, path).Exec(`PRAGMA user_version = 999`); err != nil {
			t.Fatal(err)
		}
	},
}

// TestDamagedCacheKeepsHistory damages the cache of a running installation. A
// read fails, and the background refresh rebuilds the cache. The retained
// records and the observed requests must survive.
func TestDamagedCacheKeepsHistory(t *testing.T) {
	for name, damage := range damages {
		t.Run(
			name,
			func(t *testing.T) {
				parser := &transcriptParser{transcripts: map[string]FileStamp{}, scans: nil}

				for index := range 200 {
					parser.transcripts[fmt.Sprintf("/transcripts/%03d", index)] = FileStamp{Size: 1}
				}

				idx := testIndex(t, scan, parser)
				if err := idx.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}

				delete(parser.transcripts, "/transcripts/000")
				if err := idx.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}

				observed := "claude:/transcripts/001"
				idx.recordObservedRequest(t.Context(), fixtureOldRequest, observed)
				damage(t, idx.cachePath)

				damaged := testIndex(t, scan, parser)
				damaged.cachePath, damaged.retainedPath = idx.cachePath, idx.retainedPath
				if _, err := damaged.List(t.Context()); err == nil {
					t.Fatal("List accepted a damaged cache")
				}

				requireRecoveredHistory(t, damaged, observed)
				requireIntegrity(t, damaged.cachePath)

				restarted := testIndex(t, scan, parser)
				restarted.cachePath, restarted.retainedPath = idx.cachePath, idx.retainedPath
				if _, err := restarted.List(t.Context()); err != nil {
					t.Fatal(err)
				}

				requireRecoveredHistory(t, restarted, observed)
			},
		)
	}
}

func requireRecoveredHistory(t *testing.T, idx *Index, conversationID string) {
	t.Helper()

	idx.debounce = 0
	idx.refreshAsync(t.Context(), RefreshReasonPeriodic)
	idx.mu.Lock()
	run := idx.refreshRun
	idx.mu.Unlock()

	if run != nil {
		<-run.done
	}

	records, err := idx.List(t.Context())
	if err != nil || len(records) != 200 {
		t.Fatalf("index lists %d records, err %v; want 199 and 1 retained", len(records), err)
	}

	resolution, err := idx.ResolveRequest(
		t.Context(),
		fixtureOldRequest,
		RequestLookupOptions{AllowFullScan: false},
	)
	if err != nil || resolution.Record.ID != conversationID {
		t.Fatalf("observed request = %+v, err %v; want %s", resolution, err, conversationID)
	}
}

// TestKilledWriterLeavesValidDatabase kills a process that writes without a
// pause. The log can lose transactions, and each remaining state is complete.
func TestKilledWriterLeavesValidDatabase(t *testing.T) {
	const reportedWrites = 60

	path := testIndex(t, scan).cachePath
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestKilledWriterProcess$")
	command.Env = append(os.Environ(), killedWriterPathVariable+"="+path)
	command.Stderr = os.Stderr

	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := command.Start(); err != nil {
		t.Fatal(err)
	}

	lines := bufio.NewScanner(output)

	for range reportedWrites {
		if !lines.Scan() {
			t.Fatalf("the writer stopped early: %v", lines.Err())
		}
	}

	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	if err := command.Wait(); err == nil {
		t.Fatal("the writer exited before the kill")
	}

	if info, err := os.Stat(util.SQLiteFilePaths(path)[0]); err != nil || info.Size() == 0 {
		t.Fatalf("the killed writer left no log: %v", err)
	}

	state, present, err := readCache(path)
	if err != nil || !present {
		t.Fatalf("read after kill: present %t, err %v", present, err)
	}

	requireOneGeneration(t, state)
	requireIntegrity(t, path)

	if err := writeCache(
		path,
		generationState("later", 3).records,
		nil,
		nil,
		state.completedAt,
	); err != nil {
		t.Fatalf("write after kill: %v", err)
	}
}

// TestKilledWriterProcess is the child process of the test above.
func TestKilledWriterProcess(t *testing.T) {
	path := os.Getenv(killedWriterPathVariable)
	if path == "" {
		t.Skip("child process only")
	}

	file := newDatabaseFile()
	file.retain()
	base := emptyCacheState()

	for generation := 0; ; generation++ {
		state := generationState("killed", generation)
		revision, err := writeCacheRows(context.Background(), &file, path, base, state)
		if err != nil {
			t.Fatal(err)
		}

		state.revision = revision
		base = state

		if _, err := fmt.Println(generation); err != nil {
			return
		}
	}
}

// TestRetainedConnectionFollowsReplacedFile covers a second process that
// replaces a damaged database while this process keeps a connection open.
func TestRetainedConnectionFollowsReplacedFile(t *testing.T) {
	path := testIndex(t, scan).cachePath
	file := newDatabaseFile()
	file.retain()
	defer file.release(t.Context(), path)

	first := generationState("first", 1)
	revision, err := writeCacheRows(t.Context(), &file, path, emptyCacheState(), first)
	if err != nil {
		t.Fatal(err)
	}

	first.revision = revision
	folder, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = folder.Close() }()
	if err := removeDamagedDatabase(t.Context(), cacheSpec, folder, path); err != nil {
		t.Fatal(err)
	}

	second := generationState("first", 2)
	if _, err := writeCacheRows(t.Context(), &file, path, first, second); err != nil {
		t.Fatal(err)
	}

	state, _, err := readCache(path)
	if err != nil {
		t.Fatal(err)
	}

	requireOneGeneration(t, state)
	requireIntegrity(t, path)
}
