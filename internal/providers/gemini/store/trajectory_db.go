package geministore

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"goodkind.io/clyde/internal/transcript"
)

type requestCandidateKind string

const (
	requestCandidateGen      requestCandidateKind = "gen"
	requestCandidateStepMeta requestCandidateKind = "step_meta"
	requestCandidateStepErr  requestCandidateKind = "step_err"
)

const (
	// StepTypeUserInput identifies a user prompt step in Antigravity steps.
	StepTypeUserInput = 14
	// StepTypePlannerResponse identifies an assistant turn step.
	StepTypePlannerResponse = 15
	// StepTypeError identifies an upstream or runtime error step.
	StepTypeError = 17
	// StepTypeCheckpoint identifies a compaction checkpoint step.
	StepTypeCheckpoint = 23
	// StepTypeSystemMessage identifies a harness system notification step.
	StepTypeSystemMessage = 101
	// StepTypeToolResult identifies a tool execution result step.
	StepTypeToolResult = 132

	// StepStatusError marks a step that ended with an execution error.
	StepStatusError = 7
)

//go:embed select_trajectory_meta.sql
var selectTrajectoryMetaQuery string

//go:embed select_trajectory_metadata_blob.sql
var selectTrajectoryMetadataBlobQuery string

//go:embed select_parent_references.sql
var selectParentReferencesQuery string

//go:embed select_latest_gen_metadata.sql
var selectLatestGenMetadataQuery string

//go:embed select_steps.sql
var selectStepsQuery string

//go:embed select_first_user_step.sql
var selectFirstUserStepQuery string

//go:embed select_gen_request_candidates.sql
var selectGenRequestCandidatesQuery string

//go:embed select_step_request_candidates.sql
var selectStepRequestCandidatesQuery string

// LoadOptions configures how Gemini and Antigravity readers filter non-chat
// content.
type LoadOptions struct {
	IncludeSystemPrompts  bool
	IncludeSystemMessages bool
	IncludeToolOutputs    bool
	IncludeInjected       bool
	HarnessTally          *transcript.HarnessStrips
}

// TrajectoryHeader holds record-shaping metadata read from one Antigravity .db
// file.
type TrajectoryHeader struct {
	CascadeID       string
	TrajectoryID    string
	WorkspaceRoot   string
	GitBranch       string
	CreatedAt       time.Time
	Model           string
	LatestRequestID string
	ForkParentID    string
	FirstUserPrompt string
}

// ReadTrajectoryHeader reads metadata, fork lineage, latest model/request ID,
// and first user prompt from one Antigravity conversations/<uuid>.db file.
//
// Discovery uses this summary reader to populate index records without loading
// every step payload from SQLite.
//
//	header, err := ReadTrajectoryHeader(ctx, dbPath)
//	if err != nil {
//		return err
//	}
//	fmt.Println(header.TrajectoryID, header.Model)
func ReadTrajectoryHeader(ctx context.Context, dbPath string) (TrajectoryHeader, error) {
	header := emptyTrajectoryHeader()

	database, err := OpenReadOnlyDatabase(ctx, dbPath)
	if err != nil {
		return header, err
	}

	defer func() { _ = database.Close() }()

	if err := readTrajectoryMetaRow(ctx, database, dbPath, &header); err != nil {
		return header, err
	}

	if err := readTrajectoryBlobRow(ctx, database, dbPath, &header); err != nil {
		return header, err
	}

	if err := readParentReferenceRow(ctx, database, dbPath, &header); err != nil {
		return header, err
	}

	if err := readLatestGenMetadataRow(ctx, database, dbPath, &header); err != nil {
		return header, err
	}

	if err := readFirstUserPromptRow(ctx, database, dbPath, &header); err != nil {
		return header, err
	}

	return header, nil
}

func emptyTrajectoryHeader() TrajectoryHeader {
	return TrajectoryHeader{
		CascadeID:       "",
		TrajectoryID:    "",
		WorkspaceRoot:   "",
		GitBranch:       "",
		CreatedAt:       time.Time{},
		Model:           "",
		LatestRequestID: "",
		ForkParentID:    "",
		FirstUserPrompt: "",
	}
}

func readTrajectoryMetaRow(
	ctx context.Context,
	database *sql.DB,
	dbPath string,
	header *TrajectoryHeader,
) error {
	exists, err := TableExists(ctx, database, "trajectory_meta")
	if err != nil {
		return err
	}

	if !exists {
		return nil
	}

	var trajectoryID, cascadeID sql.NullString
	if err := database.QueryRowContext(ctx, selectTrajectoryMetaQuery).Scan(
		&trajectoryID,
		&cascadeID,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		slog.WarnContext(
			ctx,
			"providers.gemini.store.trajectory_meta_read_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return fmt.Errorf("read trajectory_meta from %s: %w", dbPath, err)
	}

	header.TrajectoryID = strings.TrimSpace(trajectoryID.String)
	header.CascadeID = strings.TrimSpace(cascadeID.String)

	return nil
}

func readTrajectoryBlobRow(
	ctx context.Context,
	database *sql.DB,
	dbPath string,
	header *TrajectoryHeader,
) error {
	exists, err := TableExists(ctx, database, "trajectory_metadata_blob")
	if err != nil {
		return err
	}

	if !exists {
		return nil
	}

	var blob []byte
	if err := database.QueryRowContext(ctx, selectTrajectoryMetadataBlobQuery).Scan(
		&blob,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		slog.WarnContext(
			ctx,
			"providers.gemini.store.trajectory_blob_read_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return fmt.Errorf("read trajectory_metadata_blob from %s: %w", dbPath, err)
	}

	meta := DecodeTrajectoryMetadataBlob(blob)
	if header.CascadeID == "" {
		header.CascadeID = strings.TrimSpace(meta.CascadeID)
	}

	if header.TrajectoryID == "" {
		header.TrajectoryID = strings.TrimSpace(meta.TrajectoryID)
	}

	header.WorkspaceRoot = firstNonEmpty(
		DecodeWorkspaceURI(meta.CWDURI),
		DecodeWorkspaceURI(meta.WorkspaceURI),
	)
	header.GitBranch = strings.TrimSpace(meta.GitBranch)
	header.CreatedAt = meta.CreatedAt

	return nil
}

func readParentReferenceRow(
	ctx context.Context,
	database *sql.DB,
	dbPath string,
	header *TrajectoryHeader,
) error {
	exists, err := TableExists(ctx, database, "parent_references")
	if err != nil {
		return err
	}

	if !exists {
		return nil
	}

	var blob []byte
	if err := database.QueryRowContext(ctx, selectParentReferencesQuery).Scan(&blob); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		slog.WarnContext(
			ctx,
			"providers.gemini.store.parent_reference_read_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return fmt.Errorf("read parent_references from %s: %w", dbPath, err)
	}

	ref := DecodeParentReference(blob)
	if ref.ParentCascadeID != "" && ref.ParentCascadeID != header.CascadeID {
		header.ForkParentID = ref.ParentCascadeID
	}

	return nil
}

func readLatestGenMetadataRow(
	ctx context.Context,
	database *sql.DB,
	dbPath string,
	header *TrajectoryHeader,
) error {
	exists, err := TableExists(ctx, database, "gen_metadata")
	if err != nil {
		return err
	}

	if !exists {
		return nil
	}

	var blob []byte
	if err := database.QueryRowContext(ctx, selectLatestGenMetadataQuery).Scan(&blob); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		slog.WarnContext(
			ctx,
			"providers.gemini.store.gen_metadata_read_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return fmt.Errorf("read gen_metadata from %s: %w", dbPath, err)
	}

	gen := DecodeGenerationMetadata(blob)
	header.Model = firstNonEmpty(gen.ModelSlug, gen.ModelDisplayName)
	header.LatestRequestID = firstNonEmpty(gen.RequestID, gen.ResponseID)

	return nil
}

func readFirstUserPromptRow(
	ctx context.Context,
	database *sql.DB,
	dbPath string,
	header *TrajectoryHeader,
) error {
	exists, err := TableExists(ctx, database, "steps")
	if err != nil {
		return err
	}

	if !exists {
		return nil
	}

	var blob []byte
	if err := database.QueryRowContext(ctx, selectFirstUserStepQuery).Scan(&blob); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		slog.WarnContext(
			ctx,
			"providers.gemini.store.first_user_step_read_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return fmt.Errorf("read first user step from %s: %w", dbPath, err)
	}

	payload := DecodeStepPayload(StepTypeUserInput, blob)
	header.FirstUserPrompt = SplitUserPromptContent(payload.UserText, false, nil)

	return nil
}

type toolCallLocation struct {
	messageIndex int
	toolIndex    int
}

type trajectoryStepRow struct {
	index       int
	stepType    int
	status      int
	metaBlob    []byte
	payloadBlob []byte
}

type trajectoryStepAccumulator struct {
	brainDir            string
	opts                LoadOptions
	companionByStep     map[int]BrainTranscriptLine
	messages            []transcript.Message
	toolIndexByID       map[string]toolCallLocation
	emittedSystemPrompt bool
}

// ReadTrajectoryConversation reads all steps from one Antigravity .db file and
// shapes them into normalized transcript messages.
//
// Companion transcript_full.jsonl and .system_generated/steps/<idx>/output.txt
// files enrich injected metadata, system messages, and truncated tool outputs
// when present on disk alongside the SQLite trajectory.
//
//	msgs, err := ReadTrajectoryConversation(ctx, dbPath, brainDir, opts)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(msgs))
func ReadTrajectoryConversation(
	ctx context.Context,
	dbPath string,
	brainDir string,
	opts LoadOptions,
) ([]transcript.Message, error) {
	database, err := OpenReadOnlyDatabase(ctx, dbPath)
	if err != nil {
		return nil, err
	}

	defer func() { _ = database.Close() }()

	exists, err := TableExists(ctx, database, "steps")
	if err != nil {
		return nil, err
	}

	if !exists {
		return nil, nil
	}

	rows, err := database.QueryContext(ctx, selectStepsQuery)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.store.trajectory_steps_query_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("query gemini trajectory steps %s: %w", dbPath, err)
	}

	defer func() { _ = rows.Close() }()

	acc := &trajectoryStepAccumulator{
		brainDir:            brainDir,
		opts:                opts,
		companionByStep:     loadCompanionTranscriptSteps(brainDir),
		messages:            make([]transcript.Message, 0),
		toolIndexByID:       make(map[string]toolCallLocation),
		emittedSystemPrompt: false,
	}

	for rows.Next() {
		var row trajectoryStepRow
		if scanErr := rows.Scan(
			&row.index,
			&row.stepType,
			&row.status,
			&row.metaBlob,
			&row.payloadBlob,
		); scanErr != nil {
			slog.WarnContext(
				ctx,
				"providers.gemini.store.trajectory_step_scan_failed",
				"concern",
				concern,
				"path",
				dbPath,
				"err",
				scanErr,
			)

			return nil, fmt.Errorf("scan gemini trajectory step %s: %w", dbPath, scanErr)
		}

		acc.applyStep(row)
	}

	if err := rows.Err(); err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.store.trajectory_steps_iterate_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("iterate gemini trajectory steps %s: %w", dbPath, err)
	}

	return acc.messages, nil
}

func (acc *trajectoryStepAccumulator) applyStep(row trajectoryStepRow) {
	stepMeta := DecodeStepMetadata(row.metaBlob)
	payload := DecodeStepPayload(row.stepType, row.payloadBlob)
	companion, hasCompanion := acc.companionByStep[row.index]

	switch row.stepType {
	case StepTypeUserInput:
		acc.applyUserInput(row.index, stepMeta, payload, companion, hasCompanion)
	case StepTypePlannerResponse:
		acc.applyPlannerResponse(row.index, stepMeta, payload)
	case StepTypeToolResult:
		acc.applyToolResult(row.index, row.status, stepMeta, payload, companion, hasCompanion)
	case StepTypeCheckpoint:
		acc.applyCheckpoint(row.index, stepMeta, payload, companion, hasCompanion)
	case StepTypeSystemMessage:
		acc.applySystemMessage(row.index, stepMeta, companion, hasCompanion)
	case StepTypeError:
		acc.applyError(row.index, stepMeta, payload)
	}
}

func (acc *trajectoryStepAccumulator) applyUserInput(
	stepIndex int,
	stepMeta DecodedStepMetadata,
	payload DecodedStepPayload,
	companion BrainTranscriptLine,
	hasCompanion bool,
) {
	if acc.opts.IncludeSystemPrompts && !acc.emittedSystemPrompt &&
		len(payload.SystemPromptSections) > 0 {
		acc.emittedSystemPrompt = true
		acc.messages = append(
			acc.messages,
			newTranscriptMessage(
				fmt.Sprintf("step-%d-system-prompt", stepIndex),
				"system",
				transcript.MessageVisibilityTranscriptOnly,
				stepMeta.CreatedAt,
				FormatSystemPromptSections(payload.SystemPromptSections),
				"",
				nil,
				nil,
			),
		)
	}

	userText := resolveUserStepText(payload.UserText, companion, hasCompanion, acc.opts)
	if userText == "" {
		return
	}

	acc.messages = append(
		acc.messages,
		newTranscriptMessage(
			firstNonEmpty(stepMeta.StepUUID, fmt.Sprintf("step-%d", stepIndex)),
			"user",
			transcript.MessageVisibilityVisible,
			stepMeta.CreatedAt,
			userText,
			"",
			nil,
			nil,
		),
	)
}

func (acc *trajectoryStepAccumulator) applyPlannerResponse(
	stepIndex int,
	stepMeta DecodedStepMetadata,
	payload DecodedStepPayload,
) {
	tools := buildTrajectoryToolCalls(payload.ToolCalls, stepMeta.CreatedAt)
	text := strings.TrimSpace(payload.AssistantText)
	thinking := strings.TrimSpace(payload.Thinking)
	if text == "" && thinking == "" && len(tools) == 0 {
		return
	}

	msgIdx := len(acc.messages)

	acc.messages = append(
		acc.messages,
		newTranscriptMessage(
			firstNonEmpty(
				stepMeta.ResponseID,
				payload.ResponseID,
				stepMeta.StepUUID,
				fmt.Sprintf("step-%d", stepIndex),
			),
			"assistant",
			transcript.MessageVisibilityVisible,
			stepMeta.CreatedAt,
			text,
			thinking,
			tools,
			nil,
		),
	)
	for toolIdx, tool := range tools {
		if tool.ID != "" {
			acc.toolIndexByID[tool.ID] = toolCallLocation{
				messageIndex: msgIdx,
				toolIndex:    toolIdx,
			}
		}
	}
}

func (acc *trajectoryStepAccumulator) applyToolResult(
	stepIndex int,
	status int,
	stepMeta DecodedStepMetadata,
	payload DecodedStepPayload,
	companion BrainTranscriptLine,
	hasCompanion bool,
) {
	if !acc.opts.IncludeToolOutputs {
		return
	}

	outputText := resolveToolOutputText(
		acc.brainDir,
		stepIndex,
		payload.ToolOutputText,
		payload.ToolOutputSpillURI,
		companion,
		hasCompanion,
	)
	isError := status == StepStatusError || (hasCompanion && companion.Status == "ERROR")
	if loc, ok := acc.toolIndexByID[stepMeta.ToolCallID]; ok {
		acc.messages[loc.messageIndex].Tools[loc.toolIndex].Output = outputText
		acc.messages[loc.messageIndex].Tools[loc.toolIndex].IsError = isError
	} else {
		attachToolOutputFallback(acc.messages, outputText, isError)
	}
}

func (acc *trajectoryStepAccumulator) applyCheckpoint(
	stepIndex int,
	stepMeta DecodedStepMetadata,
	payload DecodedStepPayload,
	companion BrainTranscriptLine,
	hasCompanion bool,
) {
	summaryText := strings.TrimSpace(payload.CheckpointSummary)
	if summaryText == "" && hasCompanion {
		summaryText = strings.TrimSpace(companion.Content)
	}

	if summaryText == "" {
		return
	}

	compaction := &transcript.CompactionMetadata{
		Kind:                      transcript.CompactionKindSummary,
		Trigger:                   transcript.CompactionTriggerAuto,
		PreTokens:                 stepMeta.InputTokens + stepMeta.CacheReadTokens,
		PostTokens:                stepMeta.OutputTokens,
		TokensSaved:               0,
		MessagesSummarized:        0,
		ReplacementHistoryCount:   0,
		HeadUUID:                  "",
		AnchorUUID:                "",
		TailUUID:                  "",
		ContextItems:              nil,
		UserContext:               "",
		Direction:                 "",
		PreCompactDiscoveredTools: nil,
		CompactedToolIDs:          nil,
		ClearedAttachmentUUIDs:    nil,
		RawCompactMetadata:        nil,
		RawMicrocompactMetadata:   nil,
		RawSummarizeMetadata:      nil,
	}
	acc.messages = append(
		acc.messages,
		newTranscriptMessage(
			firstNonEmpty(stepMeta.StepUUID, fmt.Sprintf("step-%d", stepIndex)),
			"user",
			transcript.MessageVisibilityTranscriptOnly,
			stepMeta.CreatedAt,
			summaryText,
			"",
			nil,
			compaction,
		),
	)
}

func (acc *trajectoryStepAccumulator) applySystemMessage(
	stepIndex int,
	stepMeta DecodedStepMetadata,
	companion BrainTranscriptLine,
	hasCompanion bool,
) {
	if !acc.opts.IncludeSystemMessages {
		if acc.opts.HarnessTally != nil {
			acc.opts.HarnessTally.System++
		}

		return
	}

	if !hasCompanion || strings.TrimSpace(companion.Content) == "" {
		return
	}

	acc.messages = append(
		acc.messages,
		newTranscriptMessage(
			firstNonEmpty(stepMeta.StepUUID, fmt.Sprintf("step-%d", stepIndex)),
			"system",
			transcript.MessageVisibilityTranscriptOnly,
			stepMeta.CreatedAt,
			strings.TrimSpace(companion.Content),
			"",
			nil,
			nil,
		),
	)
}

func (acc *trajectoryStepAccumulator) applyError(
	stepIndex int,
	stepMeta DecodedStepMetadata,
	payload DecodedStepPayload,
) {
	if !acc.opts.IncludeSystemMessages {
		if acc.opts.HarnessTally != nil {
			acc.opts.HarnessTally.System++
		}

		return
	}

	errText := firstNonEmpty(payload.ErrorDetail, payload.ErrorMessage)
	if errText == "" {
		return
	}

	acc.messages = append(
		acc.messages,
		newTranscriptMessage(
			firstNonEmpty(stepMeta.StepUUID, fmt.Sprintf("step-%d", stepIndex)),
			"system",
			transcript.MessageVisibilityTranscriptOnly,
			stepMeta.CreatedAt,
			errText,
			"",
			nil,
			nil,
		),
	)
}

// MatchRequestIDInTrajectoryDB reports whether one Antigravity .db file
// contains an exact match for requestID across trajectory_meta, gen_metadata,
// steps.metadata, or error step payloads.
//
// SQLite filters candidate blobs with instr first, then the wire decoder
// verifies an exact field equality match to prevent substring false positives.
//
//	matched, err := MatchRequestIDInTrajectoryDB(ctx, dbPath, requestID)
//	if err != nil {
//		return err
//	}
//	fmt.Println(matched) // true
func MatchRequestIDInTrajectoryDB(
	ctx context.Context,
	dbPath string,
	requestID string,
) (bool, error) {
	trimmed := strings.TrimSpace(requestID)
	if trimmed == "" {
		return false, nil
	}

	database, err := OpenReadOnlyDatabase(ctx, dbPath)
	if err != nil {
		return false, err
	}

	defer func() { _ = database.Close() }()

	header := emptyTrajectoryHeader()
	if err := readTrajectoryMetaRow(ctx, database, dbPath, &header); err != nil {
		return false, err
	}

	if header.TrajectoryID == trimmed {
		return true, nil
	}

	hasGen, err := TableExists(ctx, database, "gen_metadata")
	if err != nil {
		return false, err
	}

	if hasGen {
		rows, queryErr := database.QueryContext(ctx, selectGenRequestCandidatesQuery, trimmed)
		if queryErr != nil {
			slog.WarnContext(
				ctx,
				"providers.gemini.store.request_id_query_failed",
				"concern",
				concern,
				"path",
				dbPath,
				"err",
				queryErr,
			)

			return false, fmt.Errorf("query request id candidates in %s: %w", dbPath, queryErr)
		}

		matched, scanErr := scanRequestIDCandidates(ctx, rows, dbPath, trimmed)
		if scanErr != nil || matched {
			return matched, scanErr
		}
	}

	hasSteps, err := TableExists(ctx, database, "steps")
	if err != nil {
		return false, err
	}

	if hasSteps {
		rows, queryErr := database.QueryContext(
			ctx,
			selectStepRequestCandidatesQuery,
			trimmed,
			trimmed,
		)
		if queryErr != nil {
			slog.WarnContext(
				ctx,
				"providers.gemini.store.request_id_query_failed",
				"concern",
				concern,
				"path",
				dbPath,
				"err",
				queryErr,
			)

			return false, fmt.Errorf("query request id candidates in %s: %w", dbPath, queryErr)
		}

		return scanRequestIDCandidates(ctx, rows, dbPath, trimmed)
	}

	return false, nil
}

func scanRequestIDCandidates(
	ctx context.Context,
	rows *sql.Rows,
	dbPath string,
	target string,
) (bool, error) {
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var kind string
		var blob []byte
		if scanErr := rows.Scan(&kind, &blob); scanErr != nil {
			slog.WarnContext(
				ctx,
				"providers.gemini.store.request_id_scan_failed",
				"concern",
				concern,
				"path",
				dbPath,
				"err",
				scanErr,
			)

			return false, fmt.Errorf("scan request id candidate in %s: %w", dbPath, scanErr)
		}

		if matchRequestCandidate(requestCandidateKind(kind), blob, target) {
			return true, nil
		}
	}

	if err := rows.Err(); err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.store.request_id_iterate_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"err",
			err,
		)

		return false, fmt.Errorf("iterate request id candidates in %s: %w", dbPath, err)
	}

	return false, nil
}

func matchRequestCandidate(kind requestCandidateKind, blob []byte, target string) bool {
	switch kind {
	case requestCandidateGen:
		gen := DecodeGenerationMetadata(blob)

		return gen.RequestID == target || gen.ResponseID == target ||
			gen.TrajectoryID == target
	case requestCandidateStepMeta:
		meta := DecodeStepMetadata(blob)

		return meta.RequestID == target || meta.ResponseID == target
	case requestCandidateStepErr:
		payload := DecodeStepPayload(StepTypeError, blob)

		return payload.ErrorRequestID == target
	default:
		return false
	}
}

func resolveUserStepText(
	protoText string,
	companion BrainTranscriptLine,
	hasCompanion bool,
	opts LoadOptions,
) string {
	if hasCompanion && strings.TrimSpace(companion.Content) != "" {
		return SplitUserPromptContent(companion.Content, opts.IncludeInjected, opts.HarnessTally)
	}

	return SplitUserPromptContent(protoText, opts.IncludeInjected, opts.HarnessTally)
}

func resolveToolOutputText(
	brainDir string,
	stepIndex int,
	protoOutput string,
	spillURI string,
	companion BrainTranscriptLine,
	hasCompanion bool,
) string {
	if spillPath := DecodeWorkspaceURI(spillURI); spillPath != "" {
		if full, ok := readSpillOutputFile(spillPath); ok {
			return full
		}
	}

	if fallbackPath := StepOutputPath(brainDir, stepIndex); fallbackPath != "" {
		if full, ok := readSpillOutputFile(fallbackPath); ok {
			return full
		}
	}

	if strings.TrimSpace(protoOutput) != "" {
		return strings.TrimSpace(protoOutput)
	}

	if hasCompanion {
		if strings.TrimSpace(companion.Error) != "" && strings.TrimSpace(companion.Content) == "" {
			return strings.TrimSpace(companion.Error)
		}

		return strings.TrimSpace(companion.Content)
	}

	return ""
}

func readSpillOutputFile(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}

		return "", false
	}

	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return "", false
	}

	return trimmed, true
}

func buildTrajectoryToolCalls(
	calls []DecodedToolCall,
	timestamp time.Time,
) []transcript.ToolCall {
	if len(calls) == 0 {
		return nil
	}

	out := make([]transcript.ToolCall, 0, len(calls))
	for _, call := range calls {
		raw := json.RawMessage(nil)
		if strings.TrimSpace(call.ArgsJSON) != "" {
			raw = json.RawMessage(call.ArgsJSON)
		}

		input := transcript.ToolInputJSON{Raw: raw}
		display, lang := ToolDisplayText(call.Name, input)
		var callTime *time.Time
		if !timestamp.IsZero() {
			copyTime := timestamp
			callTime = &copyTime
		}

		out = append(
			out,
			transcript.ToolCall{
				ID:               call.ID,
				Name:             call.Name,
				Input:            input,
				Display:          display,
				DisplayLang:      lang,
				Output:           "",
				IsError:          false,
				Attachments:      nil,
				Timestamp:        callTime,
				TimestampUnknown: callTime == nil,
			},
		)
	}

	return out
}

func attachToolOutputFallback(messages []transcript.Message, output string, isError bool) {
	for msgIdx := range slices.Backward(messages) {
		if messages[msgIdx].Role != "assistant" || len(messages[msgIdx].Tools) == 0 {
			continue
		}

		for toolIdx := range messages[msgIdx].Tools {
			if messages[msgIdx].Tools[toolIdx].Output == "" &&
				!messages[msgIdx].Tools[toolIdx].IsError {
				messages[msgIdx].Tools[toolIdx].Output = output
				messages[msgIdx].Tools[toolIdx].IsError = isError

				return
			}
		}

		return
	}
}

func newTranscriptMessage(
	uuid string,
	role string,
	visibility transcript.MessageVisibility,
	timestamp time.Time,
	text string,
	thinking string,
	tools []transcript.ToolCall,
	compaction *transcript.CompactionMetadata,
) transcript.Message {
	return transcript.Message{
		UUID:              uuid,
		ParentUUID:        "",
		LogicalParentUUID: "",
		Role:              role,
		Visibility:        visibility,
		Compaction:        compaction,
		Timestamp:         timestamp,
		Text:              text,
		Thinking:          thinking,
		HasTools:          len(tools) > 0,
		Tools:             tools,
		Attachments:       nil,
		TextParts:         nil,
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}

	return ""
}
