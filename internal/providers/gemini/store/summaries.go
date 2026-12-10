package geministore

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

//go:embed select_conversation_summaries.sql
var selectConversationSummariesQuery string

//go:embed select_archived_conversations.sql
var selectArchivedConversationsQuery string

// SummaryRow stores metadata read from conversation_summaries.db for one
// Antigravity conversation.
type SummaryRow struct {
	ConversationID       string
	Title                string
	Preview              string
	StepCount            int
	LastModifiedTime     time.Time
	WorkspaceRoots       []string
	Status               string
	Source               string
	ProjectID            string
	AgentName            string
	ParentConversationID string
	NestingDepth         int
	LastUserInputTime    time.Time
	AppDataDir           string
	Archived             bool
}

// ReadConversationSummaries reads conversation metadata and archive flags from
// one Antigravity conversation_summaries.db database.
//
// A missing database file or missing conversation_summaries table returns an
// empty map without error so discovery continues across roots that have not
// yet been initialized by Antigravity.
//
//	rows, err := ReadConversationSummaries(ctx, root.SummariesDBPath)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(rows))
func ReadConversationSummaries(
	ctx context.Context,
	dbPath string,
) (map[string]SummaryRow, error) {
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]SummaryRow{}, nil
		}

		slog.WarnContext(
			ctx,
			"providers.gemini.store.summaries_stat_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("stat conversation summaries db %s: %w", dbPath, err)
	}

	database, err := OpenReadOnlyDatabase(ctx, dbPath)
	if err != nil {
		return nil, err
	}

	defer func() { _ = database.Close() }()

	hasTable, err := TableExists(ctx, database, "conversation_summaries")
	if err != nil {
		return nil, err
	}

	if !hasTable {
		return map[string]SummaryRow{}, nil
	}

	out, err := queryConversationSummaries(ctx, database, dbPath)
	if err != nil {
		return nil, err
	}

	applyArchivedFlags(ctx, database, dbPath, out)

	return out, nil
}

func queryConversationSummaries(
	ctx context.Context,
	database *sql.DB,
	dbPath string,
) (map[string]SummaryRow, error) {
	rows, err := database.QueryContext(ctx, selectConversationSummariesQuery)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.store.summaries_query_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("query conversation summaries %s: %w", dbPath, err)
	}

	defer func() { _ = rows.Close() }()

	out := make(map[string]SummaryRow)

	for rows.Next() {
		row, hasRow, scanErr := scanSummaryRow(ctx, rows, dbPath)
		if scanErr != nil {
			return nil, scanErr
		}

		if hasRow {
			out[row.ConversationID] = row
		}
	}

	if err := rows.Err(); err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.store.summaries_iterate_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("iterate conversation summaries %s: %w", dbPath, err)
	}

	return out, nil
}

func scanSummaryRow(
	ctx context.Context,
	rows *sql.Rows,
	dbPath string,
) (SummaryRow, bool, error) {
	var (
		row               SummaryRow
		empty             SummaryRow
		rawLastModified   sql.NullString
		rawWorkspaceURIs  sql.NullString
		rawLastUserInput  sql.NullString
		title             sql.NullString
		preview           sql.NullString
		status            sql.NullString
		source            sql.NullString
		projectID         sql.NullString
		agentName         sql.NullString
		parentID          sql.NullString
		appDataDir        sql.NullString
		conversationIDRaw sql.NullString
	)
	if scanErr := rows.Scan(
		&conversationIDRaw,
		&title,
		&preview,
		&row.StepCount,
		&rawLastModified,
		&rawWorkspaceURIs,
		&status,
		&source,
		&projectID,
		&agentName,
		&parentID,
		&row.NestingDepth,
		&rawLastUserInput,
		&appDataDir,
	); scanErr != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.store.summaries_scan_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			scanErr,
		)

		return empty, false, fmt.Errorf("scan conversation summary %s: %w", dbPath, scanErr)
	}

	row.ConversationID = strings.TrimSpace(conversationIDRaw.String)
	if row.ConversationID == "" {
		return empty, false, nil
	}

	row.Title = strings.TrimSpace(title.String)
	row.Preview = strings.TrimSpace(preview.String)
	row.LastModifiedTime = parseSQLiteTimestamp(rawLastModified.String)
	row.WorkspaceRoots = ParseWorkspaceURIsJSON(rawWorkspaceURIs.String)
	row.Status = strings.TrimSpace(status.String)
	row.Source = strings.TrimSpace(source.String)
	row.ProjectID = strings.TrimSpace(projectID.String)
	row.AgentName = strings.TrimSpace(agentName.String)
	row.ParentConversationID = strings.TrimSpace(parentID.String)
	row.LastUserInputTime = parseSQLiteTimestamp(rawLastUserInput.String)
	row.AppDataDir = strings.TrimSpace(appDataDir.String)

	return row, true, nil
}

func applyArchivedFlags(
	ctx context.Context,
	database *sql.DB,
	dbPath string,
	summaries map[string]SummaryRow,
) {
	hasFTS, err := TableExists(ctx, database, "conversations_fts")
	if err != nil || !hasFTS {
		return
	}

	rows, err := database.QueryContext(ctx, selectArchivedConversationsQuery)
	if err != nil {
		slog.DebugContext(
			ctx,
			"providers.gemini.store.archived_query_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var conversationID string
		if scanErr := rows.Scan(&conversationID); scanErr != nil {
			continue
		}

		id := strings.TrimSpace(conversationID)
		if row, ok := summaries[id]; ok {
			row.Archived = true
			summaries[id] = row
		}
	}

	if rowsErr := rows.Err(); rowsErr != nil {
		slog.DebugContext(
			ctx,
			"providers.gemini.store.archived_iterate_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			rowsErr,
		)
	}
}

func parseSQLiteTimestamp(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}
	}

	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999 +0000 UTC",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC()
		}
	}

	return time.Time{}
}
