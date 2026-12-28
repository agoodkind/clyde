package parser

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"os"
	"slices"

	"goodkind.io/clyde/internal/conversation"
	zedstore "goodkind.io/clyde/internal/providers/zed/store"
)

const writeAheadLogSuffix = "-wal"

// threadContentHash identifies the stored encoding and bytes of one thread
// payload.
type threadContentHash [sha256.Size]byte

// threadsDatabaseStamp is the file state of a threads database and of its
// write-ahead log, the file that receives SQLite changes first.
type threadsDatabaseStamp struct {
	database  conversation.FileStamp
	log       conversation.FileStamp
	logExists bool
}

func (stamp threadsDatabaseStamp) equal(other threadsDatabaseStamp) bool {
	return stamp.database.Equal(other.database) &&
		stamp.logExists == other.logExists &&
		stamp.log.Equal(other.log)
}

// snapshotThread is one thread row and the result of its parse. The parse
// result includes a failure. Each Discover logs a stored failure again and
// does not decode the payload again.
type snapshotThread struct {
	// row has no Data after the parse. Later stages read only the document.
	row         zedstore.ThreadRow
	payloadSize int64
	contentHash threadContentHash
	parsed      bool
	document    zedstore.ThreadDocument
	parseErr    error
}

// threadSnapshot is the content of one threads database at one file state.
// Discover changes a copy of the thread list and never a stored snapshot.
type threadSnapshot struct {
	stamp    threadsDatabaseStamp
	reusable bool
	threads  []snapshotThread
}

// loadThreadSnapshot returns the threads of one data root. It reads the
// database only when the file state differs from the prior snapshot.
func (p *Parser) loadThreadSnapshot(
	ctx context.Context,
	root zedstore.DataRoot,
	prior threadSnapshot,
) threadSnapshot {
	// Read the stamp before the rows. A write during the row read then gives
	// the next Discover a different stamp.
	stamp, stamped := stampThreadsDatabase(root.ThreadsDBPath)
	if stamped && prior.reusable && prior.stamp.equal(stamp) {
		return threadSnapshot{
			stamp:    stamp,
			reusable: true,
			threads:  slices.Clone(prior.threads),
		}
	}

	rows, read := p.readThreadRows(ctx, root)

	return threadSnapshot{
		stamp:    stamp,
		reusable: stamped && read,
		threads:  newSnapshotThreads(rows, prior.threads),
	}
}

// nativeCandidates returns the candidates of one data root's thread rows and
// adds each thread to discovered. It keeps parse results in the snapshot.
func (p *Parser) nativeCandidates(
	ctx context.Context,
	root zedstore.DataRoot,
	snapshot threadSnapshot,
	metadataByThread map[string]metadataWithChannel,
	discovered map[string]discoveredThread,
) []conversation.ScanCandidate {
	candidates := make([]conversation.ScanCandidate, 0, len(snapshot.threads))
	rootHash := RootHash(root.RootDir)

	for index := range snapshot.threads {
		snapshotted := &snapshot.threads[index]
		row := snapshotted.row
		// A thread whose sidebar metadata names an agent is a subagent thread.
		// Discovery admits it and ScanRecord classifies it, so the one
		// conversation setting decides whether it is served. Dropping it here
		// instead would be a second, always-on skip the setting could not reach.
		metadata, ok := metadataByThread[row.ThreadID]
		if !ok {
			continue
		}

		p.parseSnapshotThread(snapshotted)
		if snapshotted.parseErr != nil {
			slog.WarnContext(
				ctx,
				"providers.zed.parser.discover_parse_thread_payload_failed",
				"concern",
				concern,
				"component",
				"zed",
				"path",
				root.ThreadsDBPath,
				"thread_id",
				row.ThreadID,
				"data_type",
				string(row.DataType),
				"err",
				snapshotted.parseErr,
			)

			continue
		}

		path := buildVirtualPathFromRootHash(rootHash, metadata.Channel, row.ThreadID)
		if path == "" {
			continue
		}

		candidates = append(
			candidates,
			conversation.ScanCandidate{
				MetadataChanged: false,
				Path:            path,
				Selector:        "",
				Stamp: conversation.FileStamp{
					Size:  snapshotted.payloadSize,
					Mtime: row.UpdatedAt,
				},
			},
		)
		discovered[path] = newNativeDiscoveredThread(
			snapshotted.row,
			snapshotted.document,
			metadata.Metadata,
			root.RootDir,
			metadata.Channel,
		)
	}

	return candidates
}

// newSnapshotThreads pairs each row with the prior parse result of that
// thread when the stored payload is equal.
func newSnapshotThreads(
	rows []zedstore.ThreadRow,
	prior []snapshotThread,
) []snapshotThread {
	priorByID := make(map[string]int, len(prior))
	for index := range prior {
		priorByID[prior[index].row.ThreadID] = index
	}

	threads := make([]snapshotThread, 0, len(rows))

	for _, row := range rows {
		var thread snapshotThread
		thread.row = row
		thread.payloadSize = int64(len(row.Data))
		thread.contentHash = hashThreadContent(row)

		index, found := priorByID[row.ThreadID]
		if found && prior[index].parsed && prior[index].contentHash == thread.contentHash {
			thread.setParseResult(prior[index].document, prior[index].parseErr)
		}

		threads = append(threads, thread)
	}

	return threads
}

// parseSnapshotThread decodes a thread payload the first time a Discover
// needs it. A thread without sidebar metadata stays undecoded.
func (p *Parser) parseSnapshotThread(thread *snapshotThread) {
	if thread.parsed {
		return
	}

	thread.setParseResult(p.parseThread(thread.row.DataType, thread.row.Data))
}

func (thread *snapshotThread) setParseResult(
	document zedstore.ThreadDocument,
	parseErr error,
) {
	thread.document = document
	thread.parseErr = parseErr
	thread.parsed = true
	thread.row.Data = nil
}

func hashThreadContent(row zedstore.ThreadRow) threadContentHash {
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(row.DataType))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write(row.Data)

	var contentHash threadContentHash
	hasher.Sum(contentHash[:0])

	return contentHash
}

// stampThreadsDatabase reads the file state of a threads database. The result
// is false when a state is unknown. The caller must then read the database.
func stampThreadsDatabase(path string) (threadsDatabaseStamp, bool) {
	var stamp threadsDatabaseStamp

	database, err := os.Stat(path)
	if err != nil {
		return stamp, false
	}

	stamp.database = conversation.FileStamp{Size: database.Size(), Mtime: database.ModTime()}

	log, err := os.Stat(path + writeAheadLogSuffix)
	if errors.Is(err, os.ErrNotExist) {
		return stamp, true
	}

	if err != nil {
		return stamp, false
	}

	stamp.log = conversation.FileStamp{Size: log.Size(), Mtime: log.ModTime()}
	stamp.logExists = true

	return stamp, true
}
