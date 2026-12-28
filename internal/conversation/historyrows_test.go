package conversation

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

const observedTestConversation = "cursor:one"

func readObservedDatabase(t *testing.T, path string) observedRequestMap {
	t.Helper()

	var observed observedRequestMap
	present, err := readDatabase(
		t.Context(),
		observedSpec,
		path,
		func(ctx context.Context, transaction *sql.Tx) error {
			var readErr error
			observed, _, readErr = readObservedRows(ctx, transaction)

			return readErr
		},
	)
	if err != nil || !present {
		t.Fatalf("read observed requests: present %t, err %v", present, err)
	}

	return observed
}

func observe(t *testing.T, idx *Index, requestID string) {
	t.Helper()
	idx.recordObservedRequest(t.Context(), requestID, observedTestConversation)
}

// TestObservedImportRepeatsAfterDowngrade changes the JSON file as an earlier
// version does after a downgrade.
func TestObservedImportRepeatsAfterDowngrade(t *testing.T) {
	idx := testIndex(t, unchangedScan)
	path := idx.observedDatabasePath()
	twin := observedRequest{RequestID: fixtureTwinRequest, ConversationIDs: []string{"cursor:twin"}}

	writeLegacyObserved(t, legacyObservedPath(path), fixtureObserved())
	if err := idx.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	observe(t, idx, fixtureLatestRequest)
	writeLegacyObserved(t, legacyObservedPath(path), append(fixtureObserved(), twin))

	upgraded := reopenIndex(t, idx)
	if err := upgraded.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	want := observedRequestMap{
		fixtureSharedRequest: {"copilot:agent", "cursor:one"},
		fixtureOldRequest:    {"cursor:one"},
		fixtureLatestRequest: {"cursor:one"},
		fixtureTwinRequest:   {"cursor:twin"},
	}
	if got := readObservedDatabase(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("observed requests = %v, want %v", got, want)
	}

	if !reflect.DeepEqual(upgraded.observedRequests, want) {
		t.Fatalf("requests in memory = %v, want %v", upgraded.observedRequests, want)
	}
}

// TestTruncatedObservedFileStaysForRepair checks that a damaged JSON file does
// not block the index, and that the index imports a repaired file.
func TestTruncatedObservedFileStaysForRepair(t *testing.T) {
	const truncated = `{"version":1,"entries":[{"request_id":"2f`

	idx := testIndex(t, unchangedScan)
	path := idx.observedDatabasePath()
	writeFixtureFile(t, legacyObservedPath(path), []byte(truncated))

	if _, err := idx.List(t.Context()); err != nil {
		t.Fatal(err)
	}

	observe(t, idx, fixtureLatestRequest)

	if body := readTestFile(t, legacyObservedPath(path)); body != truncated {
		t.Fatal("the index changed the damaged JSON file")
	}

	writeLegacyObserved(t, legacyObservedPath(path), fixtureObserved())
	if err := reopenIndex(t, idx).Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	if observed := readObservedDatabase(t, path); len(observed) != 3 {
		t.Fatalf("observed requests = %v, want 3", observed)
	}
}

func TestDamagedObservedDatabaseImportsJSONAgain(t *testing.T) {
	for name, damage := range damages {
		t.Run(
			name,
			func(t *testing.T) {
				idx := testIndex(t, unchangedScan)
				path := idx.observedDatabasePath()
				entries := fixtureObserved()

				for index := range 500 {
					entries = append(
						entries,
						observedRequest{
							RequestID:       fmt.Sprintf("00000000-0000-4000-8000-%012d", index),
							ConversationIDs: []string{observedTestConversation},
						},
					)
				}

				writeLegacyObserved(t, legacyObservedPath(path), entries)
				if err := idx.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}

				damage(t, path)

				restarted := reopenIndex(t, idx)
				if _, err := restarted.List(t.Context()); err != nil {
					t.Fatal(err)
				}

				if found := len(restarted.observedRequests); found != len(entries) {
					t.Fatalf("lookups read %d requests, want %d", found, len(entries))
				}

				if err := restarted.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}

				if observed := readObservedDatabase(t, path); len(observed) != len(entries) {
					t.Fatalf("database has %d requests, want %d", len(observed), len(entries))
				}

				requireIntegrity(t, path)

				if _, err := os.Stat(path + databaseDamagedSuffix); err != nil {
					t.Fatalf("the index deleted the damaged database: %v", err)
				}
			},
		)
	}
}

// TestFailedObservedWriteIsRepeated blocks the first write with a file in the
// place of the state folder.
func TestFailedObservedWriteIsRepeated(t *testing.T) {
	idx := testIndex(t, unchangedScan)
	idx.retainedPath = filepath.Join(t.TempDir(), "state", retainedFilename)
	if _, err := idx.List(t.Context()); err != nil {
		t.Fatal(err)
	}

	folder := filepath.Dir(idx.retainedPath)
	writeFixtureFile(t, folder, nil)
	observe(t, idx, fixtureOldRequest)

	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}

	if err := idx.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	if observed := readObservedDatabase(t, idx.observedDatabasePath()); len(observed) != 1 {
		t.Fatalf("observed requests = %v, want the pair of the failed write", observed)
	}
}

func TestTwoProcessesAddObservedRequests(t *testing.T) {
	const pairsPerWriter = 30

	first := testIndex(t, unchangedScan)
	second := reopenIndex(t, first)

	var writers sync.WaitGroup

	for writer, idx := range []*Index{first, second} {
		writers.Go(func() {
			for index := range pairsPerWriter {
				observe(t, idx, fmt.Sprintf("%08d-0000-4000-8000-%012d", writer, index))
				observe(t, idx, fixtureSharedRequest)
			}
		})
	}

	writers.Wait()

	path := first.observedDatabasePath()
	if observed := readObservedDatabase(t, path); len(observed) != 2*pairsPerWriter+1 {
		t.Fatalf("database has %d requests, want %d", len(observed), 2*pairsPerWriter+1)
	}

	requireIntegrity(t, path)
}
