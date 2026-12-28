package slogger

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"goodkind.io/lm-semantic-search/activity"
)

func TestWorkerActivityPreservesRepeatedEventsAndFiltersSensitiveFields(t *testing.T) {
	root := t.TempDir()
	policy := testSetupPolicy(root)
	policy.ActivityRoot = root
	previous := slog.Default()
	defer slog.SetDefault(previous)
	closer, err := SetupWithPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}

	at := time.Date(2026, time.July, 1, 0, 30, 15, 123, time.UTC)
	logger := WithConcern(slog.Default(), "conversation.semantic")
	belowThreshold := slog.NewRecord(at, slog.LevelDebug, "below_threshold", 0)
	if err := logger.Handler().Handle(t.Context(), belowThreshold); err != nil {
		t.Fatal(err)
	}

	record := slog.NewRecord(
		at,
		slog.LevelInfo,
		"daemon.conversation_semantic_sync.pass_skipped_engine_busy",
		0,
	)
	record.AddAttrs(
		slog.String("job_id", "upsert-1"),
		slog.Group("details", slog.String("body", "private-body"), slog.Int("count", 2)),
	)

	for range 7 {
		if err := logger.Handler().Handle(t.Context(), record.Clone()); err != nil {
			t.Fatal(err)
		}
	}

	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}

	records, _, err := activity.Read(root, at, time.Hour, "", 10)
	if err != nil {
		t.Fatal(err)
	}

	if len(records) != 7 {
		t.Fatalf("expected seven records across all sinks, got %d", len(records))
	}

	for _, raw := range records {
		var event struct {
			Time    time.Time `json:"time"`
			Message string    `json:"msg"`
			Concern string    `json:"concern"`
			JobID   string    `json:"job_id"`
			Details struct {
				Count int `json:"count"`
			} `json:"details"`
		}
		if err := json.Unmarshal([]byte(raw), &event); err != nil {
			t.Fatal(err)
		}

		if !event.Time.Equal(at) || event.Message != record.Message || event.JobID != "upsert-1" ||
			event.Concern != "conversation.semantic" || event.Details.Count != 2 ||
			strings.Contains(raw, "private-body") || strings.Contains(raw, "\n") {
			t.Fatalf(
				"the activity record changed the source fields or included private content: %s",
				raw,
			)
		}
	}
}

func TestActivityRequiresAnEnabledWorkerLog(t *testing.T) {
	for _, test := range []struct {
		name    string
		worker  bool
		enabled bool
	}{
		{name: "CLI", worker: false, enabled: true},
		{name: "disabled daemon log", worker: true, enabled: false},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				root := t.TempDir()
				policy := testSetupPolicy(root)
				if test.worker {
					policy.ActivityRoot = root
				}

				policy.ProcessSink.Enabled = test.enabled
				previous := slog.Default()
				defer slog.SetDefault(previous)
				closer, err := SetupWithPolicy(policy)
				if err != nil {
					t.Fatal(err)
				}

				at := time.Date(2026, time.July, 1, 1, 0, 0, 0, time.UTC)
				record := slog.NewRecord(at, slog.LevelInfo, "daemon.test", 0)
				if err := slog.Default().Handler().Handle(t.Context(), record); err != nil {
					t.Fatal(err)
				}

				if err := closer.Close(); err != nil {
					t.Fatal(err)
				}

				records, _, err := activity.Read(root, at, time.Hour, "", 1)
				if err != nil || len(records) != 0 {
					t.Fatalf(
						"Reading an inactive worker log returned %v with error %v",
						records,
						err,
					)
				}
			},
		)
	}
}
