package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/modeldiscovery"
	"goodkind.io/clyde/internal/livetrack"
)

const modelDiscoveryTestTimeout = 5 * time.Second

type fakeModelLister struct {
	results []error
	calls   chan struct{}
}

func (lister *fakeModelLister) ListModels(_ context.Context) ([]modeldiscovery.Model, error) {
	var err error
	if len(lister.results) > 0 {
		err = lister.results[0]
		lister.results = lister.results[1:]
	}

	defer func() { lister.calls <- struct{}{} }()

	if err != nil {
		return nil, err
	}

	return []modeldiscovery.Model{{ID: "claude-discovered-9"}}, nil
}

type fakeModelSink struct {
	mu        sync.Mutex
	snapshots [][]modeldiscovery.Model
}

func (sink *fakeModelSink) SetDiscoveredModels(models []modeldiscovery.Model) {
	sink.mu.Lock()
	defer sink.mu.Unlock()

	sink.snapshots = append(sink.snapshots, models)
}

func (sink *fakeModelSink) snapshotCount() int {
	sink.mu.Lock()
	defer sink.mu.Unlock()

	return len(sink.snapshots)
}

func waitForListCall(t *testing.T, calls <-chan struct{}) {
	t.Helper()

	select {
	case <-calls:
	case <-time.After(modelDiscoveryTestTimeout):
		t.Fatal("model discovery pass did not run")
	}
}

func TestModelDiscoveryWorkerRunsFirstPassAndStopsOnQuiesce(t *testing.T) {
	lister := &fakeModelLister{results: nil, calls: make(chan struct{}, 4)}
	sink := &fakeModelSink{}
	ticks := make(chan time.Time)
	worker := newModelDiscoveryWorker(lister, sink, slog.New(slog.NewTextHandler(io.Discard, nil)))
	worker.ticker = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	group := livetrack.NewGroup(livetrack.GroupOptions{Log: nil})

	done := worker.start(t.Context(), group)
	waitForListCall(t, lister.calls)

	group.Quiesce(
		t.Context(),
		"test.stop",
		livetrack.Budget{Cap: modelDiscoveryTestTimeout, IdleGrace: 0},
	)

	select {
	case <-done:
	default:
		t.Fatal("model discovery worker still running after Quiesce")
	}

	if sink.snapshotCount() != 1 {
		t.Fatalf("snapshots = %d after first pass, want 1", sink.snapshotCount())
	}
}

func TestModelDiscoveryWorkerKeepsLastSnapshotAfterFailedPass(t *testing.T) {
	lister := &fakeModelLister{
		results: []error{nil, errors.New("upstream unavailable")},
		calls:   make(chan struct{}, 4),
	}
	sink := &fakeModelSink{}
	ticks := make(chan time.Time)
	worker := newModelDiscoveryWorker(lister, sink, slog.New(slog.NewTextHandler(io.Discard, nil)))
	worker.ticker = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	group := livetrack.NewGroup(livetrack.GroupOptions{Log: nil})

	worker.start(t.Context(), group)
	waitForListCall(t, lister.calls)
	ticks <- time.Time{}
	waitForListCall(t, lister.calls)

	group.Quiesce(
		t.Context(),
		"test.stop",
		livetrack.Budget{Cap: modelDiscoveryTestTimeout, IdleGrace: 0},
	)

	if sink.snapshotCount() != 1 {
		t.Fatalf("snapshots = %d, want only the first successful pass", sink.snapshotCount())
	}
}
