package conversation

import (
	"os"
	"slices"
	"sync"
	"time"
)

const (
	// reorientSnapshotLimit bounds how many rendered transcripts stay in
	// memory.
	reorientSnapshotLimit = 4
	// reorientSnapshotIdle is how long a snapshot without a reader is valid.
	reorientSnapshotIdle = 2 * time.Minute
)

// StampIdentifiedParser is implemented by a parser that reads the messages of
// some records from one plain file only. The index reuses rendered output of
// these records while the size and modification time of the file are unchanged.
type StampIdentifiedParser interface {
	Parser
	// FileStampIdentifies reports whether the size and modification time of
	// the record's artifact identify the messages of the conversation.
	FileStampIdentifies(record Record) bool
}

// reorientSnapshotKey contains every input of a rendered snapshot.
type reorientSnapshotKey struct {
	current       ReorientConversationRef
	artifactPath  string
	selector      string
	size          int64
	mtimeUnixNano int64
	options       ReorientOptions
}

type reorientSnapshotEntry struct {
	key      reorientSnapshotKey
	snapshot reorientSnapshot
	usedAt   time.Time
}

// reorientSnapshotCache keeps the snapshots that readers page through. The
// entries are in use order with the most recent entry last.
type reorientSnapshotCache struct {
	mu      sync.Mutex
	now     func() time.Time
	entries []reorientSnapshotEntry
}

func newReorientSnapshotCache(now func() time.Time) *reorientSnapshotCache {
	return &reorientSnapshotCache{mu: sync.Mutex{}, now: now, entries: nil}
}

// dropIdle removes entries without a recent reader. The caller must hold the
// lock.
func (cache *reorientSnapshotCache) dropIdle(now time.Time) {
	cache.entries = slices.DeleteFunc(
		cache.entries,
		func(entry reorientSnapshotEntry) bool {
			return now.Sub(entry.usedAt) >= reorientSnapshotIdle
		},
	)
}

func (cache *reorientSnapshotCache) get(key reorientSnapshotKey) (reorientSnapshot, bool) {
	var missing reorientSnapshot

	cache.mu.Lock()
	defer cache.mu.Unlock()

	now := cache.now()
	cache.dropIdle(now)

	position := slices.IndexFunc(
		cache.entries,
		func(entry reorientSnapshotEntry) bool { return entry.key == key },
	)
	if position < 0 {
		return missing, false
	}

	entry := cache.entries[position]
	entry.usedAt = now
	cache.entries = append(slices.Delete(cache.entries, position, position+1), entry)

	return entry.snapshot.detached(), true
}

func (cache *reorientSnapshotCache) put(key reorientSnapshotKey, snapshot reorientSnapshot) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	now := cache.now()
	cache.dropIdle(now)
	cache.entries = slices.DeleteFunc(
		cache.entries,
		func(entry reorientSnapshotEntry) bool { return entry.key == key },
	)

	if len(cache.entries) >= reorientSnapshotLimit {
		cache.entries = slices.Delete(cache.entries, 0, 1)
	}

	cache.entries = append(
		cache.entries,
		reorientSnapshotEntry{key: key, snapshot: snapshot.detached(), usedAt: now},
	)
}

// detached returns a snapshot with its own warnings. Each page call appends
// to the warnings, and concurrent calls must not share that memory.
func (snapshot reorientSnapshot) detached() reorientSnapshot {
	snapshot.Warnings = slices.Clone(snapshot.Warnings)

	return snapshot
}

// reusedReorientSnapshot returns the cached snapshot of an unchanged artifact
// or renders a new one. A failed stat skips the cache, and the render then
// reports the state of the artifact.
func (idx *Index) reusedReorientSnapshot(
	current Record,
	options ReorientOptions,
) (reorientSnapshot, error) {
	before, identified := idx.reorientFileStamp(current)
	if !identified {
		return idx.renderReorientSnapshot(current, options)
	}

	key := reorientSnapshotKey{
		current:       conversationRef(current),
		artifactPath:  current.ArtifactPath,
		selector:      current.Selector,
		size:          before.Size,
		mtimeUnixNano: before.Mtime.UnixNano(),
		options:       options,
	}
	if snapshot, found := idx.reorientSnapshots.get(key); found {
		return snapshot, nil
	}

	snapshot, err := idx.renderReorientSnapshot(current, options)
	if err != nil {
		return reorientSnapshot{}, err
	}

	// A write during the render can mix two file states under one stamp.
	after, identified := idx.reorientFileStamp(current)
	if identified && after.Equal(before) {
		idx.reorientSnapshots.put(key, snapshot)
	}

	return snapshot, nil
}

func (idx *Index) reorientFileStamp(record Record) (FileStamp, bool) {
	var empty FileStamp
	parser, err := idx.registry.Lookup(record.Provider)
	if err != nil {
		return empty, false
	}

	stamped, ok := parser.(StampIdentifiedParser)
	if !ok || !stamped.FileStampIdentifies(record) {
		return empty, false
	}

	info, err := os.Stat(record.ArtifactPath)
	if err != nil || !info.Mode().IsRegular() {
		return empty, false
	}

	return FileStamp{Size: info.Size(), Mtime: info.ModTime()}, true
}
