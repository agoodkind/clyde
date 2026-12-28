package localbackendcli_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestStatusRetainsSandboxActivityAfterShutdown(t *testing.T) {
	t.Setenv("CLYDE_SLOG_PATH", "")
	home := writeLocalProofHome(t)
	roots := newLocalProofRoots(t)
	seedLocalProofRawCache(t, home, roots)
	sandbox := startLocalProofDaemon(
		t,
		buildClydeCLI(t),
		home,
		"--local",
		"--root",
		roots.Base,
		"--ingestion-enabled",
		"--search-enabled",
	)
	waitForLocalProofRows(t, sandbox)
	sandbox.stop()

	status := sandbox.status(t)
	metrics, records, found := strings.Cut(status, "\n{")
	if !found || !strings.Contains(metrics, "daemon.responding false") {
		t.Fatalf("Expected daemon metrics before the activity records:\n%s", status)
	}

	var written int
	var passes int

	for line := range strings.Lines("{" + records) {
		var event struct {
			Time        time.Time `json:"time"`
			Message     string    `json:"msg"`
			JobID       string    `json:"job_id"`
			RowsWritten int       `json:"rows_written"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("Expected one JSON event per line, got %q: %v", line, err)
		}

		if event.Time.IsZero() || event.Message == "" {
			t.Fatalf("Expected the original timestamp and event name in %s", line)
		}

		switch event.Message {
		case localProofUpsertEvent:
			if event.JobID == "" {
				t.Fatalf("The completed upsert omitted the job ID: %s", line)
			}

			written += event.RowsWritten
		case "daemon.conversation_semantic_sync.pass_completed":
			passes++
		}
	}

	if written != localProofAllRows || passes == 0 {
		t.Fatalf(
			"Expected %d rows and a completed sync, got %d rows and %d passes",
			localProofAllRows,
			written,
			passes,
		)
	}
}
