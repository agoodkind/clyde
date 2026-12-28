package capture

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"math/rand/v2"
	"testing"
	"time"
)

//go:embed testdata/bodies_table.sql
var bodiesTableSQL string

//go:embed testdata/insert_whole_body.sql
var insertWholeBodySQL string

const selectBodySQL = `SELECT b.content_type, b.is_text, b.truncated, b.data FROM bodies b JOIN requests r ON r.id = b.request_row_id WHERE r.request_id = ? AND b.which = ?`

func randomBytes(seed uint64, size int) []byte {
	source := rand.New(rand.NewPCG(seed, seed))

	data := make([]byte, size)
	for index := range data {
		data[index] = byte(source.UintN(256))
	}

	return data
}

func recordBodies(t *testing.T, store *Store, bodies map[string][]byte, order ...string) {
	t.Helper()

	for _, requestID := range order {
		store.Record(Record{
			Timestamp:   time.Now(),
			RequestID:   requestID,
			RequestType: "application/test",
			RequestBody: bodies[requestID],
		})
	}

	if err := store.Close(context.Background(), "test"); err != nil {
		t.Fatal(err)
	}
}

func assertBody(t *testing.T, database *sql.DB, requestID string, want []byte) {
	t.Helper()

	var contentType string
	var isText, truncated int
	var data []byte
	if err := database.QueryRow(selectBodySQL, requestID, "request").Scan(
		&contentType,
		&isText,
		&truncated,
		&data,
	); err != nil {
		t.Fatalf("read %s: %v", requestID, err)
	}

	if !bytes.Equal(data, want) || contentType != "application/test" || truncated != 0 {
		t.Errorf(
			"%s = %d bytes, type %q, truncated %d; want %d equal bytes",
			requestID,
			len(data),
			contentType,
			truncated,
			len(want),
		)
	}
}

// TestStoresRepeatedBodyTextOnce sends a conversation that grows, as a client
// does, and checks the bytes that each body returns and the stored size.
func TestStoresRepeatedBodyTextOnce(t *testing.T) {
	store := openTestStore(t, Config{})
	history := randomBytes(1, 400_000)
	bodies := map[string][]byte{
		"small": {0, 255, 0, 10},
		"first": history,
		// A changed start moves every later byte to another position.
		"second": append(append([]byte("a new start"), history...), randomBytes(2, 5_000)...),
		"third":  append(bytes.Clone(history), 0),
	}
	recordBodies(t, store, bodies, "small", "first", "second", "third")

	database := openVerifier(t, store.CurrentSegmentPath())

	for requestID, want := range bodies {
		assertBody(t, database, requestID, want)
	}

	var stored int
	if err := database.QueryRow(`SELECT sum(length(content)) FROM body_pieces`).Scan(
		&stored,
	); err != nil {
		t.Fatal(err)
	}

	if limit := len(history) * 3 / 2; stored > limit {
		t.Errorf("stored %d bytes for a history of %d bytes", stored, len(history))
	}
}

// TestKeepsBodiesTableOfEarlierFile covers an update in the middle of an hour.
func TestKeepsBodiesTableOfEarlierFile(t *testing.T) {
	directory := t.TempDir()

	earlier := openVerifier(t, testSegmentPath(t, directory))
	if _, err := earlier.Exec(bodiesTableSQL); err != nil {
		t.Fatal(err)
	}

	store := openTestStore(t, Config{Dir: directory})
	body := randomBytes(3, 50_000)
	recordBodies(t, store, map[string][]byte{"after": body}, "after")

	kind, err := readBodiesKind(t.Context(), earlier)
	if err != nil || kind != bodiesTable {
		t.Errorf("bodies = %q, %v; want a table", kind, err)
	}

	assertBody(t, earlier, "after", body)
}

// TestAcceptsWholeBodyOfEarlierVersion covers a downgrade in the middle of an
// hour. An earlier version inserts each body into the bodies table.
func TestAcceptsWholeBodyOfEarlierVersion(t *testing.T) {
	store := openTestStore(t, Config{})
	before := randomBytes(4, 50_000)
	recordBodies(t, store, map[string][]byte{"before": before}, "before")

	database := openVerifier(t, store.CurrentSegmentPath())

	result, err := database.Exec(`INSERT INTO requests (ts, request_id) VALUES (1, 'whole')`)
	if err != nil {
		t.Fatal(err)
	}

	rowID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}

	whole := append([]byte{0}, before...)
	if _, err := database.Exec(insertWholeBodySQL, rowID, whole); err != nil {
		t.Fatal(err)
	}

	assertBody(t, database, "whole", whole)
	assertBody(t, database, "before", before)
}

// TestInvalidRecordDoesNotStopItsBatch closes the store while records wait, and
// the store then writes them in one batch.
func TestInvalidRecordDoesNotStopItsBatch(t *testing.T) {
	store := openTestStore(t, Config{})
	valid := queuedRecord{record: Record{RequestID: "valid", RequestType: "application/test"}}
	valid.record.RequestBody = []byte("body")

	invalid := valid
	invalid.record.RequestID = "invalid"
	invalid.record.DecodedRequest = &DecodedBody{Format: "test", RepresentationJSON: nil}

	database := openVerifier(t, store.CurrentSegmentPath())
	if _, err := database.Exec(
		`CREATE TRIGGER reject BEFORE INSERT ON requests WHEN new.request_id = 'invalid' BEGIN SELECT RAISE(ABORT, 'rejected'); END`,
	); err != nil {
		t.Fatal(err)
	}

	later := valid
	later.record.RequestID = "later"
	store.insertBatch(t.Context(), []queuedRecord{valid, invalid, later})

	var saved int
	if err := database.QueryRow(`SELECT count(*) FROM requests`).Scan(&saved); err != nil {
		t.Fatal(err)
	}

	if saved != 2 {
		t.Errorf("saved %d records, want 2", saved)
	}

	assertBody(t, database, "later", []byte("body"))
}

// TestTwoWritersShareOneFile covers a reload. The previous worker writes its last
// records while the next worker already uses the file.
func TestTwoWritersShareOneFile(t *testing.T) {
	directory := t.TempDir()
	previous := openTestStore(t, Config{Dir: directory})
	next := openTestStore(t, Config{Dir: directory})
	history := randomBytes(5, 100_000)
	bodies := map[string][]byte{}

	for index, store := range []*Store{previous, next, previous, next} {
		requestID := string(rune('a' + index))
		bodies[requestID] = append(bytes.Clone(history), byte(index))
		record := queuedRecord{
			record: Record{
				RequestID:   requestID,
				RequestType: "application/test",
				RequestBody: bodies[requestID],
			},
		}
		store.insertBatch(t.Context(), []queuedRecord{record})
	}

	for _, store := range []*Store{previous, next} {
		if err := store.Close(context.Background(), "test"); err != nil {
			t.Fatal(err)
		}
	}

	database := openVerifier(t, next.CurrentSegmentPath())

	for requestID, want := range bodies {
		assertBody(t, database, requestID, want)
	}
}

// TestCollectsRecordsUntilTheStoreCloses uses a delay that the test cannot
// survive. The batch must end when the store closes.
func TestCollectsRecordsUntilTheStoreCloses(t *testing.T) {
	store := newStore(Config{QueueDepth: 8}, nil, nil, nil)
	store.saveDelay = 24 * time.Hour

	for _, requestID := range []string{"second", "third"} {
		store.records <- queuedRecord{record: Record{RequestID: requestID}}
	}

	close(store.done)

	first := queuedRecord{record: Record{RequestID: "first"}}
	batch := newWaitingWrites()
	batch.addRecord(first)
	store.collectWaiting(&batch)
	if len(batch.records) != 3 {
		t.Errorf("batch has %d records, want 3", len(batch.records))
	}
}

func TestLargeRecordEndsTheBatch(t *testing.T) {
	store := newStore(Config{QueueDepth: 8}, nil, nil, nil)
	store.saveDelay = 24 * time.Hour

	first := queuedRecord{record: Record{RequestBody: make([]byte, maximumBatchBytes)}}
	batch := newWaitingWrites()
	batch.addRecord(first)
	store.collectWaiting(&batch)
	if len(batch.records) != 1 {
		t.Errorf("batch has %d records, want 1", len(batch.records))
	}
}
