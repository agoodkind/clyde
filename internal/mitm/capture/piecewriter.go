package capture

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"maps"
)

// digestLength is the part of a SHA-256 digest that identifies a piece.
const digestLength = 16

//go:embed body_schema.sql
var bodySchemaSQL string

//go:embed sql/bodies_kind.sql
var bodiesKindSQL string

//go:embed sql/insert_body_facts.sql
var insertBodyFactsSQL string

//go:embed sql/insert_body_piece.sql
var insertBodyPieceSQL string

//go:embed sql/insert_body_digest.sql
var insertBodyDigestSQL string

//go:embed sql/read_body_digests.sql
var readBodyDigestsSQL string

//go:embed sql/insert_body_part.sql
var insertBodyPartSQL string

// bodiesKind is the type of the bodies object in a capture file.
type bodiesKind string

const (
	bodiesMissing bodiesKind = ""
	bodiesTable   bodiesKind = "table"
	bodiesView    bodiesKind = "view"
)

func readBodiesKind(ctx context.Context, database *sql.DB) (bodiesKind, error) {
	var kind string

	err := database.QueryRowContext(ctx, bodiesKindSQL).Scan(&kind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.WarnContext(ctx, "mitm.capture.inspect_bodies_failed", "err", err)

		return bodiesMissing, fmt.Errorf("capture: inspect bodies: %w", err)
	}

	return bodiesKind(kind), nil
}

// applyBodySchema adds the piece tables to a new file. A file of an earlier
// Clyde version keeps its bodies table.
func applyBodySchema(ctx context.Context, database *sql.DB) error {
	kind, err := readBodiesKind(ctx, database)
	if err != nil || kind == bodiesTable {
		return err
	}

	if _, err := database.ExecContext(ctx, bodySchemaSQL); err != nil {
		slog.WarnContext(ctx, "mitm.capture.apply_body_schema_failed", "err", err)

		return fmt.Errorf("capture: apply body schema: %w", err)
	}

	return nil
}

// pieceDigest identifies the content of a piece.
type pieceDigest [digestLength]byte

// pieceWriter stores bodies as pieces in one capture file. Two writers can use
// one file during a reload. Each one then stores a new piece itself.
type pieceWriter struct {
	// saved has the pieces of committed transactions, and pending has the pieces
	// of the open transaction.
	saved   map[pieceDigest]int64
	pending map[pieceDigest]int64
}

// newPieceWriter returns nil for a file with a bodies table.
func newPieceWriter(ctx context.Context, database *sql.DB) (*pieceWriter, error) {
	kind, err := readBodiesKind(ctx, database)
	if err != nil || kind != bodiesView {
		return nil, err
	}

	writer := &pieceWriter{
		saved:   map[pieceDigest]int64{},
		pending: map[pieceDigest]int64{},
	}
	if err := writer.readDigests(ctx, database); err != nil {
		return nil, err
	}

	return writer, nil
}

func (writer *pieceWriter) readDigests(ctx context.Context, database *sql.DB) error {
	rows, err := database.QueryContext(ctx, readBodyDigestsSQL)
	if err != nil {
		return pieceError(ctx, "read body digests", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var pieceID int64
		var digest []byte
		if err := rows.Scan(&pieceID, &digest); err != nil {
			return pieceError(ctx, "scan body digest", err)
		}

		if len(digest) == digestLength {
			writer.saved[pieceDigest(digest)] = pieceID
		}
	}

	if err := rows.Err(); err != nil {
		return pieceError(ctx, "read body digests", err)
	}

	return nil
}

// finish keeps the pieces of a committed transaction. It forgets the pieces of
// a transaction that failed, because the file does not contain them.
func (writer *pieceWriter) finish(committed bool) {
	if writer == nil {
		return
	}

	if committed {
		maps.Copy(writer.saved, writer.pending)
	}

	clear(writer.pending)
}

// bodyRow is one body with the facts that the capture stores beside it.
type bodyRow struct {
	requestRowID int64
	which        BodySide
	contentType  string
	isText       bool
	truncated    bool
	data         []byte
}

func (writer *pieceWriter) write(ctx context.Context, transaction *sql.Tx, body bodyRow) error {
	which := string(body.which)
	if _, err := transaction.ExecContext(
		ctx,
		insertBodyFactsSQL,
		body.requestRowID,
		which,
		body.contentType,
		boolToInt(body.isText),
		boolToInt(body.truncated),
	); err != nil {
		return pieceError(ctx, "insert body facts", err)
	}

	position := 0

	for piece := range bodyPieces(body.data) {
		pieceID, err := writer.pieceID(ctx, transaction, piece)
		if err != nil {
			return err
		}

		if _, err := transaction.ExecContext(
			ctx,
			insertBodyPartSQL,
			body.requestRowID,
			which,
			position,
			pieceID,
		); err != nil {
			return pieceError(ctx, "insert body part", err)
		}

		position++
	}

	return nil
}

// pieceID returns the row of a piece, and inserts a piece that is new in the
// file.
func (writer *pieceWriter) pieceID(
	ctx context.Context,
	transaction *sql.Tx,
	piece []byte,
) (int64, error) {
	sum := sha256.Sum256(piece)

	digest := pieceDigest(sum[:digestLength])
	if pieceID, found := writer.saved[digest]; found {
		return pieceID, nil
	}

	if pieceID, found := writer.pending[digest]; found {
		return pieceID, nil
	}

	result, err := transaction.ExecContext(ctx, insertBodyPieceSQL, piece)
	if err != nil {
		return 0, pieceError(ctx, "insert body piece", err)
	}

	pieceID, err := result.LastInsertId()
	if err != nil {
		return 0, pieceError(ctx, "read body piece id", err)
	}

	if _, err := transaction.ExecContext(ctx, insertBodyDigestSQL, pieceID, digest[:]); err != nil {
		return 0, pieceError(ctx, "insert body digest", err)
	}

	writer.pending[digest] = pieceID

	return pieceID, nil
}

func pieceError(ctx context.Context, operation string, err error) error {
	slog.WarnContext(ctx, "mitm.capture.piece_write_failed", "operation", operation, "err", err)

	return fmt.Errorf("capture: %s: %w", operation, err)
}
