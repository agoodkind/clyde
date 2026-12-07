package capture

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const evidenceTestMessageID = "msg_evidence"

func writeEvidenceExchange(t *testing.T, dir string, at time.Time, requestID string) {
	t.Helper()

	store, err := Open(
		context.Background(),
		Config{
			DBPath: filepath.Join(dir, "capture.db"),
			Dir:    dir,
			Now:    func() time.Time { return at },
		},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := store.StartWriter(context.Background()); err != nil {
		t.Fatalf("StartWriter: %v", err)
	}

	response := []byte(`{"output":[{"id":"` + evidenceTestMessageID + `"}]}`)
	store.Record(Record{
		Timestamp:    at,
		Client:       evidenceUpstreamClient,
		Path:         evidenceResponsesPath,
		Status:       200,
		RequestID:    requestID,
		RequestBody:  []byte("upstream request"),
		ResponseBody: response,
	})
	store.Record(Record{
		Timestamp:    at,
		Client:       evidenceIngressClient,
		Path:         evidenceResponsesPath,
		Status:       200,
		RequestID:    requestID,
		RequestBody:  []byte("client request"),
		ResponseBody: response,
	})

	if err := store.Close(context.Background(), "test"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func evidenceRequestIDs(
	t *testing.T,
	read func(func(ExchangeEvidence) bool) error,
) []string {
	t.Helper()

	var requestIDs []string
	err := read(func(evidence ExchangeEvidence) bool {
		requestIDs = append(requestIDs, evidence.RequestID)

		return true
	})
	if err != nil {
		t.Fatalf("read evidence: %v", err)
	}

	return requestIDs
}

func TestReadExchangeEvidenceReadsHourFilesInTimeRange(t *testing.T) {
	dir := t.TempDir()
	writeEvidenceExchange(t, dir, time.Date(2026, time.December, 6, 10, 0, 0, 0, time.UTC), "ten")
	writeEvidenceExchange(
		t,
		dir,
		time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC),
		"twelve",
	)
	writeEvidenceExchange(
		t,
		dir,
		time.Date(2026, time.December, 6, 14, 0, 0, 0, time.UTC),
		"fourteen",
	)
	query := ExchangeEvidenceQuery{
		Dir:       dir,
		MessageID: evidenceTestMessageID,
		Start:     time.Date(2026, time.December, 6, 9, 30, 0, 0, time.UTC),
		End:       time.Date(2026, time.December, 6, 12, 30, 0, 0, time.UTC),
		Limit:     16,
	}

	requestIDs := evidenceRequestIDs(
		t,
		func(visit func(ExchangeEvidence) bool) error {
			return ReadExchangeEvidence(context.Background(), query, visit)
		},
	)
	if !slices.Equal(requestIDs, []string{"ten", "twelve"}) {
		t.Fatalf("evidence request ids = %v, want [ten twelve]", requestIDs)
	}
}

func TestReadExchangeEvidenceSkipsHourFileDeletedAfterListing(t *testing.T) {
	dir := t.TempDir()
	writeEvidenceExchange(t, dir, time.Date(2026, time.December, 6, 10, 0, 0, 0, time.UTC), "ten")
	writeEvidenceExchange(
		t,
		dir,
		time.Date(2026, time.December, 6, 11, 0, 0, 0, time.UTC),
		"eleven",
	)
	writeEvidenceExchange(
		t,
		dir,
		time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC),
		"twelve",
	)
	files, err := listHourFiles(dir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("listHourFiles: %v", err)
	}

	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.Path)
	}

	if err := os.Remove(files[1].Path); err != nil {
		t.Fatalf("remove %s: %v", files[1].Path, err)
	}

	query := ExchangeEvidenceQuery{
		Dir:       dir,
		MessageID: evidenceTestMessageID,
		Start:     time.Date(2026, time.December, 6, 9, 0, 0, 0, time.UTC),
		End:       time.Date(2026, time.December, 6, 13, 0, 0, 0, time.UTC),
		Limit:     16,
	}

	requestIDs := evidenceRequestIDs(
		t,
		func(visit func(ExchangeEvidence) bool) error {
			return readEvidenceFiles(context.Background(), paths, query, visit)
		},
	)
	if !slices.Equal(requestIDs, []string{"ten", "twelve"}) {
		t.Fatalf("evidence request ids = %v, want [ten twelve]", requestIDs)
	}
}
