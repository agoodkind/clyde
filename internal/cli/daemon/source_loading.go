package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/conversation/vectorsearch"
	daemonsvc "goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/transcript"
)

var (
	errSourceStoreReaderUnavailable   = errors.New("source store reader is unavailable")
	errCorrectionNativeRecordsMissing = errors.New(
		"cannot correct timestamps with missing native records",
	)
)

// loadStoreSource builds semantic documents from a provider's source store
// messages.
func (run repairTimestampsRun) loadStoreSource(
	ctx context.Context,
	record conversation.Record,
) (vectorsearch.TimestampSourceRepairSource, error) {
	empty := emptyStoreSource(record.ID)
	reader, found := daemonsvc.ConversationSourceStoreReader(record.Provider)
	if !found {
		slog.WarnContext(
			ctx,
			"cli.daemon.repair_timestamps.source_store_reader_unavailable",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"conversation_id",
			record.ID,
			"provider",
			record.Provider,
		)

		return empty, fmt.Errorf(
			"%w for provider %q",
			errSourceStoreReaderUnavailable,
			record.Provider,
		)
	}

	empty.MatchText = reader.SourceMatchText
	kinds := conversation.NewContentKindSet(
		conversation.ContentKindChat,
		conversation.ContentKindThinking,
		conversation.ContentKindToolCalls,
	)
	source, stored, err := reader.SourceStoreMessages(
		ctx,
		record,
		daemonsvc.SemanticConversationLoadOptions(kinds),
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.daemon.repair_timestamps.source_store_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return empty, fmt.Errorf("read source store messages: %w", err)
	}

	if run.correction != nil && source.MissingNativeRecords > 0 {
		return empty, correctionNativeRecordsMissing(ctx, record.ID, source.MissingNativeRecords)
	}

	messages := source.Messages
	if !stored {
		if strings.TrimSpace(record.ArtifactPath) == "" {
			return empty, nil
		}

		messages, err = run.loadTranscriptSourceMessages(ctx, record, kinds)
		if err != nil {
			return empty, err
		}
	}

	built, copies, err := buildStoreSourceDocuments(ctx, record, messages, source.Copies, kinds)
	empty.Documents = built.Docs
	if err != nil {
		return empty, err
	}

	empty.CopyDocuments = copies.Docs
	empty.ToolCallsComplete = source.ToolCallsComplete
	empty.MissingNativeRecords = source.MissingNativeRecords
	empty.GroupedUsers = source.GroupedUsers

	empty.ActualUsers = source.ActualUsers
	for _, bounded := range source.ComposerBoundedTimes {
		empty.ComposerBoundedDates = append(empty.ComposerBoundedDates, bounded.Unix())
	}

	empty.ToolCalls = sourceToolTimes(source.ToolCalls)
	if stored && source.ToolCallsComplete && strings.TrimSpace(record.ArtifactPath) != "" {
		empty.Transcript, err = run.loadSourceTranscript(ctx, record, kinds)
		if err != nil {
			return empty, err
		}
	}

	return empty, nil
}

func emptyStoreSource(conversationID string) vectorsearch.TimestampSourceRepairSource {
	return vectorsearch.TimestampSourceRepairSource{
		ConversationID:       conversationID,
		Documents:            nil,
		MatchText:            nil,
		CopyDocuments:        nil,
		ToolCalls:            nil,
		ToolCallsComplete:    false,
		MissingNativeRecords: 0,
		GroupedUsers:         nil,
		ActualUsers:          nil,
		Transcript:           vectorsearch.SourceTranscript{Calls: nil, Users: nil},
		Corrections:          nil,
		ComposerBoundedDates: nil,
	}
}

func (run repairTimestampsRun) loadTranscriptSourceMessages(
	ctx context.Context,
	record conversation.Record,
	kinds conversation.ContentKindSet,
) ([]transcript.Message, error) {
	messages, err := run.index.LoadMessagesWithOptions(
		record,
		daemonsvc.SemanticConversationLoadOptions(kinds),
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.daemon.repair_timestamps.transcript_source_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return messages, fmt.Errorf("read transcript source messages: %w", err)
	}

	return messages, nil
}

func buildStoreSourceDocuments(
	ctx context.Context,
	record conversation.Record,
	messages []transcript.Message,
	copyMessages []transcript.Message,
	kinds conversation.ContentKindSet,
) (daemonsvc.SemanticConversationDocuments, daemonsvc.SemanticConversationDocuments, error) {
	var empty daemonsvc.SemanticConversationDocuments
	built, err := daemonsvc.BuildSemanticConversationDocuments(record, messages, kinds)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.daemon.repair_timestamps.source_documents_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return empty, empty, fmt.Errorf("build source store documents: %w", err)
	}

	copies, err := daemonsvc.BuildSemanticConversationDocuments(record, copyMessages, kinds)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.daemon.repair_timestamps.source_copies_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return built, empty, fmt.Errorf("build source copy documents: %w", err)
	}

	return built, copies, nil
}

func correctionNativeRecordsMissing(ctx context.Context, conversationID string, missing int) error {
	slog.WarnContext(
		ctx,
		"cli.daemon.repair_timestamps.correction_native_records_missing",
		"concern",
		"cli.daemon",
		"component",
		"cli",
		"conversation_id",
		conversationID,
		"missing",
		missing,
	)

	return fmt.Errorf("%w: %d", errCorrectionNativeRecordsMissing, missing)
}

func sourceToolTimes(calls []conversation.SourceToolCall) []vectorsearch.SourceToolTime {
	toolTimes := make([]vectorsearch.SourceToolTime, 0, len(calls))
	for _, call := range calls {
		stamp := vectorsearch.MissingTimestampUnix
		if !call.Timestamp.IsZero() {
			stamp = call.Timestamp.Unix()
		}

		toolTimes = append(
			toolTimes,
			vectorsearch.SourceToolTime{
				CallID:         call.Tool.ID,
				Input:          call.Tool.Input.Raw,
				Name:           call.Tool.Name,
				Display:        call.Tool.Display,
				LangHint:       call.Tool.DisplayLang,
				TimestampUnix:  stamp,
				Reason:         call.Reason,
				MessageStart:   call.MessageStart,
				AfterUser:      call.AfterUser,
				GroupedMessage: call.GroupedMessage,
				GroupedOrdinal: call.GroupedOrdinal,
				ActualMessage:  call.ActualMessage,
				ActualOrdinal:  call.ActualOrdinal,
			},
		)
	}

	return toolTimes
}

// loadSourceTranscript returns tool calls and user turns with their positions
// in the loaded transcript.
func (run repairTimestampsRun) loadSourceTranscript(
	ctx context.Context,
	record conversation.Record,
	kinds conversation.ContentKindSet,
) (vectorsearch.SourceTranscript, error) {
	result := vectorsearch.SourceTranscript{Calls: nil, Users: nil}
	messages, err := run.index.LoadMessagesWithOptions(
		record,
		daemonsvc.SemanticConversationLoadOptions(kinds),
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.daemon.repair_timestamps.source_transcript_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return result, fmt.Errorf("read source transcript: %w", err)
	}

	for message, loaded := range messages {
		if loaded.Role == storedUserRoleName {
			result.Users = append(
				result.Users,
				transcript.UserTurn{Message: message, Text: strings.ToValidUTF8(loaded.Text, "")},
			)
		}

		for ordinal, tool := range loaded.Tools {
			result.Calls = append(
				result.Calls,
				vectorsearch.SourceTranscriptCall{
					Message: message,
					Ordinal: ordinal,
					Name:    tool.Name,
					Input:   tool.Input.Raw,
				},
			)
		}
	}

	return result, nil
}

func (run repairTimestampsRun) loadSource(
	ctx context.Context,
	record conversation.Record,
) (vectorsearch.TimestampRepairSource, error) {
	empty := vectorsearch.TimestampRepairSource{
		ConversationID:      record.ID,
		Documents:           nil,
		NormalizeStoredText: nil,
	}
	messages, err := run.index.LoadMessagesWithOptions(
		record,
		daemonsvc.SemanticConversationLoadOptions(run.contentKinds),
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.daemon.repair_timestamps.messages_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return empty, fmt.Errorf("load conversation messages: %w", err)
	}

	built, err := daemonsvc.BuildSemanticConversationDocuments(record, messages, run.contentKinds)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.daemon.repair_timestamps.documents_failed",
			"concern",
			"cli.daemon",
			"component",
			"cli",
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return empty, fmt.Errorf("build conversation documents: %w", err)
	}

	slog.DebugContext(
		ctx,
		"cli.daemon.repair_timestamps.source_loaded",
		"concern",
		"cli.daemon",
		"component",
		"cli",
		"conversation_id",
		record.ID,
		"documents",
		len(built.Docs),
	)
	source := vectorsearch.TimestampRepairSource{
		ConversationID:      record.ID,
		Documents:           built.Docs,
		NormalizeStoredText: nil,
	}
	if normalizer, found := daemonsvc.ConversationStoredTextNormalizer(record.Provider); found {
		source.NormalizeStoredText = normalizer.NormalizeStoredText
	}

	return source, nil
}
