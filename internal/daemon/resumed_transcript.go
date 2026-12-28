package daemon

import (
	"context"
	"math"
	"slices"
	"sync"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/conversation/semsearch"
)

const (
	// semanticResumeMaxBytes bounds the estimated memory of all kept
	// documents. A conversation above the bound is not kept.
	semanticResumeMaxBytes int64 = 64 << 20
	// The overheads estimate the memory of each value without its text.
	semanticEntryOverheadBytes int64 = 512
	semanticDocOverheadBytes   int64 = 192
	semanticToolOverheadBytes  int64 = 96
)

// conversationSemanticResumeIndex is implemented by an index that can
// continue a load of a transcript that grew.
type conversationSemanticResumeIndex interface {
	LoadResumedMessages(
		record conversation.Record,
		point conversation.ResumePoint,
		opts conversation.LoadOptions,
	) (conversation.ResumedMessages, bool, error)
}

var _ conversationSemanticResumeIndex = (*conversation.Index)(nil)

// semanticResumeEntry is the state after the last complete line of one
// transcript. Its documents and counts exclude an unterminated last line.
type semanticResumeEntry struct {
	projection   semanticProjection
	artifactPath string
	point        conversation.ResumePoint
	built        SemanticConversationDocuments
}

func (entry semanticResumeEntry) estimatedBytes() int64 {
	total := semanticEntryOverheadBytes +
		int64(cap(entry.built.Docs))*semanticDocOverheadBytes
	for _, doc := range entry.built.Docs {
		total += int64(len(doc.Text)) + int64(len(doc.Thinking))
		for _, tool := range doc.Tools {
			total += semanticToolOverheadBytes + int64(len(tool.Name)) +
				int64(len(tool.Display)) + int64(len(tool.LangHint)) + int64(len(tool.Output))
		}
	}

	return total
}

type keptResumeEntry struct {
	entry   semanticResumeEntry
	bytes   int64
	usedSeq int64
}

// semanticResumeStore keeps the most recently loaded transcripts up to
// maxBytes. Prefetch loads conversations from several goroutines.
type semanticResumeStore struct {
	mu         sync.Mutex
	maxBytes   int64
	totalBytes int64
	useSeq     int64
	kept       map[string]keptResumeEntry
}

func newSemanticResumeStore(maxBytes int64) *semanticResumeStore {
	return &semanticResumeStore{
		mu:         sync.Mutex{},
		maxBytes:   maxBytes,
		totalBytes: 0,
		useSeq:     0,
		kept:       make(map[string]keptResumeEntry),
	}
}

func (store *semanticResumeStore) get(conversationID string) (semanticResumeEntry, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	kept, found := store.kept[conversationID]

	return kept.entry, found
}

func (store *semanticResumeStore) put(conversationID string, entry semanticResumeEntry) {
	bytes := entry.estimatedBytes()
	store.mu.Lock()
	defer store.mu.Unlock()
	store.remove(conversationID)
	if bytes > store.maxBytes {
		return
	}

	for store.totalBytes+bytes > store.maxBytes {
		store.removeOldest()
	}

	store.useSeq++
	store.kept[conversationID] = keptResumeEntry{entry: entry, bytes: bytes, usedSeq: store.useSeq}
	store.totalBytes += bytes
}

// retain drops the entries of conversations that left the index.
func (store *semanticResumeStore) retain(seen map[string]bool) {
	store.mu.Lock()
	defer store.mu.Unlock()

	for conversationID := range store.kept {
		if !seen[conversationID] {
			store.remove(conversationID)
		}
	}
}

// remove requires the lock.
func (store *semanticResumeStore) remove(conversationID string) {
	store.totalBytes -= store.kept[conversationID].bytes
	delete(store.kept, conversationID)
}

// removeOldest requires the lock and at least one entry.
func (store *semanticResumeStore) removeOldest() {
	oldestID := ""
	oldestSeq := int64(math.MaxInt64)

	for conversationID, kept := range store.kept {
		if kept.usedSeq < oldestSeq {
			oldestID = conversationID
			oldestSeq = kept.usedSeq
		}
	}

	store.remove(oldestID)
}

// loadResumedDocs builds the documents of a conversation from the kept
// documents and the lines after its resume point. The second result is false
// when the provider cannot resume, and the caller then loads every message.
func (w *conversationSemanticSyncWorker) loadResumedDocs(
	ctx context.Context,
	record conversation.Record,
) (SemanticConversationDocuments, bool, error) {
	index, ok := w.index.(conversationSemanticResumeIndex)
	if !ok {
		return emptySemanticDocuments(), false, nil
	}

	projection := newSemanticProjection(record, w.contentKinds)

	entry, found := w.resume.get(record.ID)
	if !found || entry.projection != projection || entry.artifactPath != record.ArtifactPath {
		var fresh semanticResumeEntry
		entry = fresh
	}

	loaded, supported, err := index.LoadResumedMessages(
		record,
		entry.point,
		SemanticConversationLoadOptions(w.contentKinds),
	)
	if err != nil {
		return emptySemanticDocuments(), true, w.loadFailure(ctx, record, err)
	}

	if !supported {
		return emptySemanticDocuments(), false, nil
	}

	complete := entry.built
	firstIndex := entry.point.MessageCount
	if !loaded.Resumed {
		complete = emptySemanticDocuments()
		complete.Docs = make([]semsearch.SemDoc, 0, len(loaded.Complete))
		firstIndex = 0
	}

	// Earlier results can share this memory. They stay valid because append
	// writes only after their last document.
	if err := projection.appendMessages(
		&complete,
		firstIndex,
		loaded.Complete,
		w.contentKinds,
	); err != nil {
		return emptySemanticDocuments(), true, err
	}

	complete.InjectedStripped += loaded.CompleteStrips.Injected
	complete.SystemStripped += loaded.CompleteStrips.System
	w.resume.put(
		record.ID,
		semanticResumeEntry{
			projection:   projection,
			artifactPath: record.ArtifactPath,
			point:        loaded.Next,
			built:        complete,
		},
	)

	built := complete
	built.Docs = slices.Clip(complete.Docs)
	if err := projection.appendMessages(
		&built,
		loaded.Next.MessageCount,
		loaded.Trailing,
		w.contentKinds,
	); err != nil {
		return emptySemanticDocuments(), true, err
	}

	built.InjectedStripped += loaded.TrailingStrips.Injected
	built.SystemStripped += loaded.TrailingStrips.System
	w.log.DebugContext(
		ctx,
		"daemon.conversation_semantic_sync.transcript_loaded",
		"concern",
		"conversation.semantic",
		"component",
		"daemon",
		"conversation_id",
		record.ID,
		"resumed",
		loaded.Resumed,
		"parsed_lines",
		loaded.ParsedLines,
		"complete_offset",
		loaded.Next.CompleteOffset,
	)

	return built, true, nil
}
