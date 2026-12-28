package conversation

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"iter"
	"maps"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"goodkind.io/clyde/internal/providerid"
	"goodkind.io/clyde/internal/transcript"
	"goodkind.io/clyde/internal/util"
)

//go:embed testdata/rows/log_cache_changes.sql
var logCacheChangesSQL string

//go:embed testdata/rows/take_changes.sql
var takeChangesSQL string

const (
	fixtureSharedRequest = "174a2844-95e6-4172-8124-8dee93c58b48"
	fixtureOldRequest    = "2fd243b2-5b7f-4ebf-81f2-efa8d6fd095f"
	fixtureLatestRequest = "13bcb000-6ab4-4774-942b-232bfd653d4c"
	fixtureTwinRequest   = "99999999-95e6-4172-8124-8dee93c58b48"
)

// fixtureState has two artifacts with one conversation ID and one update time.
// Only their stored order decides which one a lookup returns.
func fixtureState() cacheState {
	updated := time.Date(2026, 12, 1, 9, 30, 0, 123456789, time.FixedZone("", 3600))
	stamp := FileStamp{Size: 31, Mtime: updated}

	first := testRecord("cursor:one", ProviderCursor, "one", "first <title> & more")
	first.UpdatedAt = updated
	first.LatestRequestID = fixtureLatestRequest
	first.Lineage = &Lineage{ParentNativeID: "parent"}

	twin := testRecord("cursor:twin", ProviderCursor, "twin", "twin b")
	twin.UpdatedAt = updated
	twin.ArtifactPath = "/tmp/b/twin"
	twin.LatestRequestID = fixtureTwinRequest

	otherTwin := twin
	otherTwin.Title = "twin a"
	otherTwin.ArtifactPath = "/tmp/a/twin"

	agent := testRecord("copilot:agent", ProviderCopilot, "agent", "agent")
	agent.Selector = "agent-1"
	agent.Origin = OriginSubagent

	records := []Record{agent, first, twin, otherTwin}
	stamps := map[string]FileStamp{"/tmp/without-record": stamp}

	for _, record := range records {
		stamps[recordKey(record.ArtifactPath, record.Selector)] = stamp
	}

	return cacheState{
		records: records,
		stamps:  stamps,
		multiStates: map[string]MultiConversationScanState{
			agent.ArtifactPath: {Stamp: stamp, CompleteOffset: 29},
		},
		completedAt: updated.Add(time.Hour).UTC(),
	}
}

func fixtureObserved() []observedRequest {
	return []observedRequest{
		{RequestID: fixtureSharedRequest, ConversationIDs: []string{"copilot:agent", "cursor:one"}},
		{RequestID: fixtureOldRequest, ConversationIDs: []string{"cursor:one"}},
	}
}

// unchangedScan returns the prior records in descending path order, which is
// also the stored order of the two artifacts in fixtureState.
func unchangedScan(_ context.Context, _ *Registry, prior scanCache) (scanResult, error) {
	result := scanResult{records: nil, stamps: prior.stamps, multiStates: prior.multiStates}
	for _, key := range slices.Backward(slices.Sorted(maps.Keys(prior.records))) {
		result.records = append(result.records, prior.records[key])
	}

	return result, nil
}

func reopenIndex(t *testing.T, previous *Index) *Index {
	t.Helper()

	idx := testIndex(t, previous.scanProvider)
	idx.cachePath = previous.cachePath
	idx.retainedPath = previous.retainedPath

	return idx
}

type indexAnswers struct {
	Records  []Record
	Stamped  []StampedRecord
	Requests []RequestResolution
}

func readAnswers(t *testing.T, idx *Index) indexAnswers {
	t.Helper()

	var answers indexAnswers
	var err error

	if answers.Records, err = idx.List(t.Context()); err != nil {
		t.Fatal(err)
	}

	if answers.Stamped, err = idx.ListWithStamps(t.Context()); err != nil {
		t.Fatal(err)
	}

	for _, requestID := range []string{
		fixtureSharedRequest,
		fixtureOldRequest,
		fixtureLatestRequest,
		fixtureTwinRequest,
	} {
		resolution, err := idx.ResolveRequest(
			t.Context(),
			requestID,
			RequestLookupOptions{AllowFullScan: false},
		)
		if err != nil {
			t.Fatal(err)
		}

		answers.Requests = append(answers.Requests, resolution)
	}

	return answers
}

// TestRowStateAnswersEqualJSONState reads one fixture from the JSON files of
// earlier versions and from the databases that the first refresh creates.
func TestRowStateAnswersEqualJSONState(t *testing.T) {
	fromJSON := testIndex(t, unchangedScan)
	cacheJSON := legacyCachePath(fromJSON.cachePath)
	observedJSON := legacyObservedPath(fromJSON.observedDatabasePath())
	writeLegacyCache(t, cacheJSON, fixtureState())
	writeLegacyObserved(t, observedJSON, fixtureObserved())

	deleted := testRecord("claude:deleted", ProviderClaude, "deleted", "deleted")
	if err := writeRetained(fromJSON.retainedPath, []Record{deleted}); err != nil {
		t.Fatal(err)
	}

	before := readTestFile(t, cacheJSON) + readTestFile(t, observedJSON)
	want := readAnswers(t, fromJSON)
	if len(want.Records) != 5 || want.Records[1].Title != "twin b" {
		t.Fatalf("unexpected fixture records: %+v", want.Records)
	}

	if _, err := os.Stat(fromJSON.cachePath); !os.IsNotExist(err) {
		t.Fatalf("a read created the database: %v", err)
	}

	if err := fromJSON.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	if after := readTestFile(t, cacheJSON) + readTestFile(t, observedJSON); after != before {
		t.Fatal("the import changed a JSON file")
	}

	for _, path := range []string{cacheJSON, observedJSON} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}

	if got := readAnswers(t, reopenIndex(t, fromJSON)); !reflect.DeepEqual(got, want) {
		t.Fatalf("row state differs from JSON state:\ngot  %+v\nwant %+v", got, want)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(body)
}

// transcriptParser scans controlled transcripts and counts the header reads.
type transcriptParser struct {
	transcripts map[string]FileStamp
	scans       []string
}

func (*transcriptParser) Provider() providerid.Provider { return providerid.ProviderClaude }

func (parser *transcriptParser) Discover(
	context.Context,
	map[string]Record,
) ([]ScanCandidate, error) {
	candidates := make([]ScanCandidate, 0, len(parser.transcripts))
	for path, stamp := range parser.transcripts {
		candidates = append(candidates, ScanCandidate{Path: path, Stamp: stamp})
	}

	return candidates, nil
}

func (parser *transcriptParser) ScanRecord(path string, stamp FileStamp) (Record, bool) {
	parser.scans = append(parser.scans, path)
	record := testRecord("claude:"+path, ProviderClaude, path, "title")
	record.ArtifactPath = path
	record.SizeBytes = stamp.Size

	return record, true
}

func (*transcriptParser) Stream(string, LoadOptions) iter.Seq2[transcript.Message, error] {
	return func(func(transcript.Message, error) bool) {}
}

func openRowVerifier(t *testing.T, path string) *sql.DB {
	t.Helper()

	database, err := sql.Open("sqlite3", util.SQLiteWALWriterDSN(path))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = database.Close() })

	return database
}

func readStrings(t *testing.T, database *sql.DB, query string) []string {
	t.Helper()

	rows, err := database.Query(query)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = rows.Close() }()

	found := make([]string, 0)

	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}

		found = append(found, value)
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	slices.Sort(found)

	return found
}

func requireIntegrity(t *testing.T, path string) {
	t.Helper()

	database := openRowVerifier(t, path)
	if result := readStrings(t, database, `PRAGMA integrity_check`); !slices.Equal(
		result,
		[]string{"ok"},
	) {
		t.Fatalf("integrity check of %s = %v", path, result)
	}
}

func TestRefreshWritesOnlyChangedRows(t *testing.T) {
	parser := &transcriptParser{transcripts: map[string]FileStamp{}, scans: nil}

	for index := range 50 {
		parser.transcripts[fmt.Sprintf("/transcripts/%02d", index)] = FileStamp{Size: 1}
	}

	idx := testIndex(t, scan, parser)
	refresh := func() {
		t.Helper()
		if err := idx.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	refresh()

	database := openRowVerifier(t, idx.cachePath)
	if _, err := database.Exec(logCacheChangesSQL); err != nil {
		t.Fatal(err)
	}

	refresh()
	if changes := readStrings(t, database, takeChangesSQL); len(changes) != 0 {
		t.Fatalf("unchanged refresh wrote %v", changes)
	}

	parser.transcripts["/transcripts/07"] = FileStamp{Size: 2}
	delete(parser.transcripts, "/transcripts/09")
	parser.transcripts["/transcripts/new"] = FileStamp{Size: 3}
	refresh()

	want := []string{
		"delete record claude:/transcripts/09",
		"delete stamp /transcripts/09",
		"insert record claude:/transcripts/new",
		"insert stamp /transcripts/new",
		"update record claude:/transcripts/07",
		"update refresh",
		"update stamp /transcripts/07",
	}
	if changes := readStrings(t, database, takeChangesSQL); !slices.Equal(changes, want) {
		t.Fatalf("refresh wrote %v, want %v", changes, want)
	}

	records, err := reopenIndex(t, idx).List(t.Context())
	if err != nil || len(records) != 51 {
		t.Fatalf("reloaded %d records with 1 retained record, err %v; want 51", len(records), err)
	}
}

// TestImportedCacheAvoidsFullScan starts from the JSON file of an earlier
// version. Only a transcript that changed later needs a header read.
func TestImportedCacheAvoidsFullScan(t *testing.T) {
	parser := &transcriptParser{
		transcripts: map[string]FileStamp{"/a": {Size: 1}, "/b": {Size: 1}, "/c": {Size: 1}},
		scans:       nil,
	}
	earlier := testIndex(t, scan, parser)
	if err := earlier.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	idx := testIndex(t, scan, parser)
	writeLegacyCache(t, legacyCachePath(idx.cachePath), earlier.stored)

	parser.scans = nil
	parser.transcripts["/b"] = FileStamp{Size: 2}
	if err := idx.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(parser.scans, []string{"/b"}) {
		t.Fatalf("import scanned %v, want only /b", parser.scans)
	}

	if state, present, err := readCache(idx.cachePath); err != nil || !present ||
		len(state.records) != 3 || !state.completedAt.Equal(idx.lastRefresh) {
		t.Fatalf("imported state = %+v, present %t, err %v", state, present, err)
	}
}

func generationState(writer string, generation int) cacheState {
	state := emptyCacheState()
	state.stamps = make(map[string]FileStamp)

	for index := range 40 {
		if index%7 == generation%7 {
			continue
		}

		id := fmt.Sprintf("claude:%02d", index)
		title := fmt.Sprintf("%s %d", writer, generation)
		record := testRecord(id, ProviderClaude, id, title)
		state.records = append(state.records, record)
		state.stamps[record.ArtifactPath] = FileStamp{Size: int64(generation)}
	}

	return state
}

// requireOneGeneration fails if the rows of two writes are mixed.
func requireOneGeneration(t *testing.T, state cacheState) {
	t.Helper()

	if len(state.records) == 0 || len(state.records) != len(state.stamps) {
		t.Fatalf("state has %d records and %d stamps", len(state.records), len(state.stamps))
	}

	var writer string
	var generation int
	if _, err := fmt.Sscanf(state.records[0].Title, "%s %d", &writer, &generation); err != nil {
		t.Fatal(err)
	}

	want := generationState(writer, generation)
	if !reflect.DeepEqual(state.records, want.records) {
		t.Fatalf("records do not equal generation %d of %s", generation, writer)
	}

	for key, stamp := range want.stamps {
		if !state.stamps[key].Equal(stamp) {
			t.Fatalf("stamp of %s = %+v, want %+v", key, state.stamps[key], stamp)
		}
	}
}

// TestTwoWritersKeepCompleteStates covers a reload and a CLI command. Each
// writer retains its connection and does not know the writes of the other.
func TestTwoWritersKeepCompleteStates(t *testing.T) {
	const generations = 40

	path := testIndex(t, scan).cachePath
	failures := make(chan error, 2)

	var writers sync.WaitGroup

	for _, writer := range []string{"first", "second"} {
		writers.Go(func() {
			file := newDatabaseFile()
			file.retain()
			defer file.release(context.Background(), path)

			base := emptyCacheState()

			for generation := range generations {
				state := generationState(writer, generation)
				revision, err := writeCacheRows(t.Context(), &file, path, base, state)
				if err != nil {
					failures <- err

					return
				}

				state.revision = revision
				base = state
			}
		})
	}

	for range generations {
		state, present, err := readCache(path)
		if err != nil {
			t.Fatal(err)
		}

		if present {
			requireOneGeneration(t, state)
		}
	}

	writers.Wait()
	close(failures)

	for err := range failures {
		t.Fatal(err)
	}

	state, _, err := readCache(path)
	if err != nil {
		t.Fatal(err)
	}

	requireOneGeneration(t, state)
	requireIntegrity(t, path)
}
