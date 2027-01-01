package vectorsearch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"goodkind.io/lm-semantic-search/indexmetrics"

	"goodkind.io/clyde/internal/conversation/semsearch"
	"goodkind.io/lm-semantic-search/collection"
)

// jobIDPrefix starts the ID of an in-process upsert. An upsert finishes before
// the call returns, and every job ID reads as completed.
const jobIDPrefix = "in-process-upsert-"

// ensureCollection creates the collection when it is absent and adds any
// declared scalar column it lacks. It runs once per collection and process.
func (c *Client) ensureCollection(ctx context.Context, collectionName string, dimension int) error {
	c.ingestMu.Lock()
	defer c.ingestMu.Unlock()
	if c.ensured[collectionName] {
		return nil
	}

	err := c.store.EnsureCollection(
		ctx,
		collection.EnsureRequest{
			Collection:  collectionName,
			Declaration: c.declaration,
			Dimension:   dimension,
		},
	)
	if err != nil {
		return failRead("ensure conversation collection "+collectionName, err)
	}

	if milvus, isMilvus := c.store.(*milvusBackend); isMilvus && milvus.shared != nil {
		// Load both collections because SharedStore reads stored vector keys before writing
		// rows, and Milvus rejects reads from a collection until it loads the collection.
		// loadStoredBatch loads existing collections, but it does not load newly created ones.
		if _, loadErr := milvus.collectionPresent(ctx, collectionName); loadErr != nil {
			return loadErr
		}
	}

	c.ensured[collectionName] = true

	return nil
}

// SyncConversationManifest returns the sorted IDs of the conversations with no
// recorded fingerprint or a recorded fingerprint that differs from the manifest.
// The records persist on disk. After a daemon restart the call reports only the
// changed conversations, and no stored row is read for the unchanged ones. A
// conversation absent from the manifest changes nothing.
func (c *Client) SyncConversationManifest(
	_ context.Context,
	collectionID string,
	manifest []semsearch.Fingerprint,
) ([]string, error) {
	if c == nil {
		return nil, errors.New("sync semantic conversation manifest: client is nil")
	}

	trimmedCollectionID := strings.TrimSpace(collectionID)
	if trimmedCollectionID == "" {
		return nil, errors.New("sync semantic conversation manifest: collection id is empty")
	}

	ids := make([]string, 0, len(manifest))

	values := make([]string, 0, len(manifest))
	for _, fingerprint := range manifest {
		ids = append(ids, fingerprint.ConversationID)
		values = append(values, fingerprint.Value)
	}

	return c.checkpoint.needed(CollectionName(trimmedCollectionID), ids, values), nil
}

// JobState reports a job started by UpsertConversationDocuments. An upsert
// finishes before it returns, and the state is always completed.
func (c *Client) JobState(_ context.Context, jobID string) (string, error) {
	if c == nil {
		return "", errors.New("get semantic job state: client is nil")
	}

	if strings.TrimSpace(jobID) == "" {
		return "", errors.New("get semantic job state: job id is empty")
	}

	return semsearch.JobStateCompleted, nil
}

// UpsertConversationDocuments writes the rows that the collection lacks for the
// delivered conversations. It loads the stored rows of the delivered
// conversations once. The call includes edited text only when the stored family
// has split metadata and content-derived row IDs. The call changes and deletes
// no stored row. A stored vector with the same content and embedding model is
// reused, and only content without a stored vector is embedded. After a
// conversation's rows are written, its manifest fingerprint is recorded on disk.
// The call returns after the work finishes.
func (c *Client) UpsertConversationDocuments(
	ctx context.Context,
	collectionID string,
	docs []semsearch.SemDoc,
	manifest []semsearch.Fingerprint,
) (string, error) {
	if c == nil {
		return "", errors.New("upsert semantic conversation documents: client is nil")
	}

	trimmedCollectionID := strings.TrimSpace(collectionID)
	if trimmedCollectionID == "" {
		return "", errors.New("upsert semantic conversation documents: collection id is empty")
	}

	collectionName := CollectionName(trimmedCollectionID)
	byConversation, order, err := groupDocuments(docs)
	if err != nil {
		return "", err
	}

	jobID := c.nextJobID()
	if len(order) == 0 {
		return jobID, nil
	}

	fingerprints := make(map[string]string, len(manifest))
	for _, fingerprint := range manifest {
		fingerprints[fingerprint.ConversationID] = fingerprint.Value
	}

	started := time.Now()
	stats := ingestStats{
		conversations: len(order),
		rowsWritten:   0,
		reused:        0,
		embedded:      0,
		split:         0,
		dropped:       0,
		timesFilled:   0,
	}

	id, err := c.writeConversations(
		ctx,
		collectionName,
		jobID,
		order,
		byConversation,
		fingerprints,
		&stats,
	)
	indexmetrics.Write(
		c.metricBackend(),
		started,
		stats.rowsWritten,
		stats.embedded,
		stats.reused,
		stats.dropped,
		err,
	)

	return id, err
}

func (c *Client) writeConversations(
	ctx context.Context,
	collectionName string,
	jobID string,
	order []string,
	byConversation map[string][]semsearch.SemDoc,
	fingerprints map[string]string,
	stats *ingestStats,
) (string, error) {
	batch, err := c.loadStoredBatch(ctx, collectionName, order)
	if err != nil {
		return "", err
	}

	// writtenConversations lists each conversation that received rows, as
	// "<conversation id>=<row count>", for the completion log record.
	writtenConversations := make([]string, 0)

	for _, conversationID := range order {
		chunks, fills, planErr := c.planConversation(
			conversationID,
			byConversation[conversationID],
			batch.state(conversationID),
		)
		if planErr != nil {
			return "", planErr
		}

		writer := newRowWriter(c, collectionName)
		if err := c.embedAndWrite(ctx, chunks, batch.reuse, writer, stats); err != nil {
			return "", err
		}

		stats.rowsWritten += writer.written
		filled, fillErr := c.fillUnknownTimes(ctx, collectionName, fills)
		if fillErr != nil {
			return "", fillErr
		}

		stats.timesFilled += filled
		if writer.written > 0 {
			writtenConversations = append(
				writtenConversations,
				fmt.Sprintf("%s=%d", conversationID, writer.written),
			)
		}

		fingerprint, found := fingerprints[conversationID]
		if !found {
			continue
		}

		c.checkpoint.record(collectionName, conversationID, fingerprint)
	}

	c.recordCompletedUpsert(ctx, collectionName, jobID, *stats, writtenConversations)

	return jobID, nil
}

func (c *Client) recordCompletedUpsert(
	ctx context.Context,
	collectionName string,
	jobID string,
	stats ingestStats,
	writtenConversations []string,
) {
	slog.InfoContext(
		ctx,
		"conversation.vectorsearch.upsert_completed",
		"job_id",
		jobID,
		"concern",
		"conversation.semantic",
		"component",
		"conversation",
		"collection",
		collectionName,
		"conversations",
		stats.conversations,
		"rows_written",
		stats.rowsWritten,
		"written_conversations",
		writtenConversations,
		"vectors_reused",
		stats.reused,
		"vectors_embedded",
		stats.embedded,
		"inputs_split",
		stats.split,
		"inputs_skipped",
		stats.dropped,
		"times_filled",
		stats.timesFilled,
	)
	c.recordUpsert(UpsertStats{
		JobID:           jobID,
		RowsWritten:     stats.rowsWritten,
		VectorsReused:   stats.reused,
		VectorsEmbedded: stats.embedded,
	})
}

func (c *Client) nextJobID() string {
	c.ingestMu.Lock()
	defer c.ingestMu.Unlock()
	c.jobCount++

	return fmt.Sprintf("%s%d", jobIDPrefix, c.jobCount)
}

func groupDocuments(docs []semsearch.SemDoc) (map[string][]semsearch.SemDoc, []string, error) {
	byConversation := make(map[string][]semsearch.SemDoc)

	for _, doc := range docs {
		conversationID := strings.TrimSpace(doc.ConversationID)
		if conversationID == "" {
			return nil, nil, errors.New("conversation id is required")
		}

		byConversation[conversationID] = append(byConversation[conversationID], doc)
	}

	order := make([]string, 0, len(byConversation))
	for conversationID := range byConversation {
		order = append(order, conversationID)
	}

	slices.Sort(order)

	return byConversation, order, nil
}

// planConversation includes edited text because a stored row does not prove
// that the current message text has been ingested.
func (c *Client) planConversation(
	conversationID string,
	docs []semsearch.SemDoc,
	state *conversationState,
) ([]storedChunk, map[string]matchedRow, error) {
	generated := make([]storedChunk, 0)
	fills := make(map[string]matchedRow)

	for _, doc := range docs {
		documentRows, err := documentChunks(doc, conversationChunkMaxBytes)
		if err != nil {
			return nil, nil, err
		}

		generated = append(generated, documentRows...)
	}

	chunks := make([]storedChunk, 0, len(generated))
	seen := make(map[string]struct{})

	for _, family := range groupFamilies(conversationID, generated) {
		unchanged := state.present(family.Key) && !state.differs(family.Key, family.Chunks)
		for _, chunk := range expandOverBudget(family.Chunks, c.byteBudget) {
			id := chunkID(chunk)
			if chunk.TimestampUnix != missingTimestampUnix &&
				state.hasUnknownTimeRow(family.Key, id) {
				fills[id] = matchedRow{
					relativePath:  chunk.RelativePath,
					timestampUnix: chunk.TimestampUnix,
				}
			}

			if unchanged {
				continue
			}

			if _, duplicate := seen[id]; duplicate {
				continue
			}

			if state.hasRow(family.Key, id) {
				continue
			}

			seen[id] = struct{}{}
			chunks = append(chunks, chunk)
		}
	}

	return chunks, fills, nil
}

// fillUnknownTimes writes known timestamps to matching stored rows after checking metadata.
func (c *Client) fillUnknownTimes(
	ctx context.Context,
	collectionName string,
	fills map[string]matchedRow,
) (int, error) {
	if len(fills) == 0 {
		return 0, nil
	}

	c.fillMu.Lock()
	defer c.fillMu.Unlock()
	switch store := c.store.(type) {
	case *localBackend:
		return store.fillUnknownTimes(ctx, collectionName, fills)
	case *milvusBackend:
		return c.fillUnknownMilvusTimes(ctx, store, collectionName, fills)
	default:
		return 0, ErrTimestampRepairUnsupported
	}
}

// fillUnknownMilvusTimes reads stored timestamps and fills eligible Milvus rows.
func (c *Client) fillUnknownMilvusTimes(
	ctx context.Context,
	milvus *milvusBackend,
	collectionName string,
	fills map[string]matchedRow,
) (int, error) {
	ids := sortedFillIDs(fills)
	stored, err := milvus.readRowTimestamps(ctx, collectionName, ids)
	if err != nil {
		return 0, err
	}

	updates := make([]timestampUpdate, 0, len(ids))
	for _, id := range ids {
		row, found := stored[id]
		if !found {
			continue
		}

		fill := fills[id]
		rewritten, apply := unknownTimeFill(
			id,
			row.metadata,
			row.timestampKnown,
			row.timestampUnix,
			fill.timestampUnix,
		)
		if !apply {
			continue
		}

		updates = append(
			updates,
			timestampUpdate{
				id:            id,
				relativePath:  fill.relativePath,
				metadata:      rewritten,
				timestampUnix: fill.timestampUnix,
			},
		)
	}

	report := TimestampRepairReport{
		Conversations:        0,
		RowsRead:             0,
		RowsCurrent:          0,
		RowsChanged:          0,
		RowsWritten:          0,
		RowsUnmatched:        0,
		RowsMissingTimestamp: 0,
		RowsAmbiguous:        0,
		RowsInvalidMetadata:  0,
	}
	if err := writeSourceTimestamps(ctx, c, milvus, collectionName, updates, &report); err != nil {
		return report.RowsWritten, err
	}

	return report.RowsWritten, nil
}

// fillUnknownTimes fills eligible local rows with known timestamps.
func (b *localBackend) fillUnknownTimes(
	ctx context.Context,
	collectionName string,
	fills map[string]matchedRow,
) (int, error) {
	columns := []collection.ScalarColumn{
		{Name: timestampUnixColumn, Type: collection.ScalarTypeInt64, Nullable: true, MaxLength: 0},
	}
	written, err := b.UpdateRows(
		ctx,
		collectionName,
		sortedFillIDs(fills),
		columns,
		func(id string, metadata string, cells map[string]collection.ScalarCell) (
			string,
			map[string]collection.ScalarValue,
			bool,
			error,
		) {
			cell := cells[timestampUnixColumn]
			want := fills[id].timestampUnix
			rewritten, apply := unknownTimeFill(
				id,
				metadata,
				cell.State == collection.ScalarCellValue,
				cell.Value.Int64,
				want,
			)
			if !apply {
				return "", nil, false, nil
			}

			return rewritten, map[string]collection.ScalarValue{
				timestampUnixColumn: timestampScalar(want),
			}, true, nil
		},
	)
	if err != nil {
		return written, failRead("fill unknown row times in "+collectionName, err)
	}

	return written, nil
}

// unknownTimeFill replaces an unknown metadata timestamp when the target is known
// and the stored scalar is null or contains the unknown marker.
func unknownTimeFill(
	id string,
	metadata string,
	scalarKnown bool,
	scalarValue int64,
	want int64,
) (string, bool) {
	if want == missingTimestampUnix || (scalarKnown && scalarValue != missingTimestampUnix) {
		return "", false
	}

	rewritten, metadataTimestamp, err := replaceMetadataTimestamp(id, metadata, want)
	if err != nil || metadataTimestamp != missingTimestampUnix {
		return "", false
	}

	return rewritten, true
}

func sortedFillIDs(fills map[string]matchedRow) []string {
	ids := make([]string, 0, len(fills))
	for id := range fills {
		ids = append(ids, id)
	}

	slices.Sort(ids)

	return ids
}
