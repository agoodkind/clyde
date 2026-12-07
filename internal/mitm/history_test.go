package mitm_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
)

func TestBaselineOperationsUseOlderShapes(t *testing.T) {
	const upstream = "claude-code"
	ctx := t.Context()
	captureDir := t.TempDir()
	cfg := capture.Config{DBPath: filepath.Join(captureDir, "capture.db"), Dir: captureDir}
	writer, err := capture.Open(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := writer.StartWriter(ctx); err != nil {
		t.Fatalf("start capture writer: %v", err)
	}

	writer.RecordShape(capture.DriftShape{
		Timestamp:      time.Now().AddDate(0, -1, 0),
		Provider:       "claude",
		Upstream:       upstream,
		Fingerprint:    "older-shape",
		RequestHeaders: map[string]string{"user-agent": "claude-cli/2.1.0"},
		RequestBody:    json.RawMessage(`{"body_type":"json_object","keys":["messages","system"]}`),
	})
	if err := writer.Close(ctx, "commit older shape"); err != nil {
		t.Fatal(err)
	}

	store, err := capture.Open(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.StartWriter(ctx); err != nil {
		t.Fatalf("start capture writer: %v", err)
	}

	t.Cleanup(func() { _ = store.Close(context.Background(), "test cleanup") })

	seed, err := mitm.SeedBaseline(ctx, store, upstream, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if seed.Flavors != 1 {
		t.Fatalf("seeded flavors = %d, want 1", seed.Flavors)
	}

	refreshOptions := mitm.BaselineRefreshOptions{Upstream: upstream}
	refresh, err := mitm.RefreshBaseline(ctx, store, refreshOptions)
	if err != nil {
		t.Fatal(err)
	}

	if refresh.Report == nil || refresh.Diverged {
		t.Fatalf("refresh = %+v, want a matching report", refresh)
	}

	check, err := mitm.RunDriftCheck(ctx, store, mitm.DriftCheckOptions{Upstream: upstream})
	if err != nil {
		t.Fatal(err)
	}

	if check.Report == nil || check.Diverged {
		t.Fatalf("drift check = %+v, want a matching report", check)
	}
}
