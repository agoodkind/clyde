package replay

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
)

//go:embed sql/has_tool_index.sql
var hasToolIndexSQL string

//go:embed sql/load_with_tools.sql
var loadWithToolsSQL string

//go:embed sql/find_tool.sql
var findToolSQL string

//go:embed sql/unique_replies.sql
var uniqueRepliesSQL string

// UniqueReplyIDs finds scopes with exactly one recorded reply.
//
// A single query checks all the requested scopes in one snapshot.
// Missing and ambiguous scopes do not appear in the result.
//
// Results:
//   - Each key identifies a scope and its value identifies a reply.
func (store Store) UniqueReplyIDs(ctx context.Context, scopes []string) (map[string]string, error) {
	database, err := store.openExisting(ctx)
	if err != nil || database == nil {
		return nil, err
	}

	defer func() { _ = database.Close() }()

	keys, err := json.Marshal(scopes)
	if err != nil {
		return nil, storeError(ctx, "encode reply scopes", err)
	}

	rows, err := database.QueryContext(ctx, uniqueRepliesSQL, string(keys))
	if err != nil {
		return nil, storeError(ctx, "find unique replies", err)
	}

	defer func() { _ = rows.Close() }()

	replies := make(map[string]string)

	for rows.Next() {
		var scope, id string
		if err := rows.Scan(&scope, &id); err != nil {
			return nil, storeError(ctx, "read reply identity", err)
		}

		replies[scope] = id
	}

	if err := rows.Err(); err != nil {
		return nil, storeError(ctx, "iterate reply identities", err)
	}

	return replies, nil
}

// Load reads a reply without creating the database.
//
// A missing database or an unknown reference returns found=false.
//
//	record, found, err := store.Load(ctx, ref)
//	if err != nil {
//		return err
//	}
//	if found {
//		fmt.Println(record.Provider)
//	}
func (store Store) Load(ctx context.Context, ref Reference) (Record, bool, error) {
	var empty Record

	database, err := store.openExisting(ctx)
	if err != nil || database == nil {
		return empty, false, err
	}

	defer func() { _ = database.Close() }()

	indexed, err := hasToolIndex(ctx, database)
	if err != nil {
		return empty, false, err
	}

	query := loadSQL
	if indexed {
		query = loadWithToolsSQL
	}

	return readRecord(ctx, database.QueryRowContext(ctx, query, ref.ConversationID, ref.ReplyID))
}

// FindToolReply returns the one reply matching a digest of ordered tool calls.
//
// A native conversation ID limits the search to that conversation. Missing or
// ambiguous matches return found=false.
//
//	record, found, err := store.FindToolReply(ctx, nativeID, digest)
//	if err != nil {
//		return err
//	}
//	if found {
//		fmt.Println(record.Reference.ReplyID)
//	}
func (store Store) FindToolReply(
	ctx context.Context,
	nativeConversationID string,
	digest string,
) (Record, bool, error) {
	var empty Record
	if digest == "" {
		return empty, false, nil
	}

	database, err := store.openExisting(ctx)
	if err != nil || database == nil {
		return empty, false, err
	}

	defer func() { _ = database.Close() }()

	indexed, err := hasToolIndex(ctx, database)
	if err != nil || !indexed {
		return empty, false, err
	}

	return readRecord(ctx, database.QueryRowContext(ctx, findToolSQL, digest, nativeConversationID))
}

func hasToolIndex(ctx context.Context, database *sql.DB) (bool, error) {
	var indexed bool
	if err := database.QueryRowContext(ctx, hasToolIndexSQL).Scan(&indexed); err != nil {
		return false, storeError(ctx, "read tool index schema", err)
	}

	return indexed, nil
}

func readRecord(ctx context.Context, row *sql.Row) (Record, bool, error) {
	var record Record
	var blocks []byte

	err := row.Scan(
		&record.Reference.ConversationID,
		&record.Reference.ReplyID,
		&record.Provider,
		&record.Digest,
		&record.VisibleDigest,
		&record.ToolDigest,
		&blocks,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return record, false, nil
	}

	if err != nil {
		return record, false, storeError(ctx, "read reply", err)
	}

	if err := json.Unmarshal(blocks, &record.Blocks); err != nil {
		return record, false, storeError(ctx, "decode blocks", err)
	}

	return record, true, nil
}
