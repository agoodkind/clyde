package capture

import (
	"path/filepath"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
)

func TestOneOffReportsReadableExchangesAcrossHours(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "capture.db")
	reader := openVerifier(t, path)
	clock := &steppedClock{current: testCaptureHour}
	var summaries []Summary
	committed := func(summary Summary) {
		summaries = append(summaries, summary)
		filter := sq.Eq{"request_row_id": summary.ID, "which": BodyRequest}
		query := sq.Select("data").From("bodies").Where(filter).RunWith(reader)
		var body string
		err := query.QueryRowContext(t.Context()).Scan(&body)
		if err != nil || body != summary.Path {
			t.Errorf("read row %d: got %q, want %q, error %v", summary.ID, body, summary.Path, err)
		}

		clock.set(testCaptureHour.Add(time.Hour))
	}

	store, err := OpenOneOff(t.Context(), dir, DefaultMaxBodyBytes, nil, committed)
	if err != nil {
		t.Fatal(err)
	}

	store.cfg.Now = clock.Now
	t.Cleanup(func() { _ = store.Close(t.Context(), "test cleanup") })
	if err := store.StartWriter(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := store.CurrentSegmentPath(); got != path {
		t.Fatalf("capture path = %q, want %q", got, path)
	}

	store.Record(Record{
		Timestamp:   testCaptureHour,
		Path:        "/first",
		RequestBody: []byte("/first"),
	})
	// A nil representation violates the decoded body constraint and rolls back the exchange.
	store.Record(Record{
		Timestamp:      testCaptureHour,
		DecodedRequest: &DecodedBody{Format: "invalid"},
	})
	store.Record(Record{
		Timestamp:   testCaptureHour.Add(time.Hour),
		Path:        "/second",
		RequestBody: []byte("/second"),
	})
	if err := store.Close(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}

	if len(summaries) != 2 || summaries[0].Path != "/first" || summaries[1].Path != "/second" {
		t.Fatalf("expected only the two committed summaries, got %+v", summaries)
	}
}
