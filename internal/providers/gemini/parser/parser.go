package parser

import (
	"context"
	"iter"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/providerid"
	geministore "goodkind.io/clyde/internal/providers/gemini/store"
	"goodkind.io/clyde/internal/transcript"
)

const (
	concern           = "providers.gemini.parser"
	readOpTimeout     = 10 * time.Second
	maxDerivedTitle   = 120
	ellipsisSuffix    = "..."
	ellipsisCutoffLen = maxDerivedTitle - len(ellipsisSuffix)
)

// Parser discovers, scans, streams, and resolves request IDs for Antigravity
// and standalone Gemini CLI conversations.
type Parser struct {
	mu         sync.Mutex
	discovered map[string]discoveredArtifact
}

var (
	_ conversation.Parser                = (*Parser)(nil)
	_ conversation.CachedDiscoveryParser = (*Parser)(nil)
	_ conversation.RequestResolver       = (*Parser)(nil)
)

// New returns a Gemini and Antigravity conversation parser.
//
// Register the returned parser with Clyde's conversation registry at daemon
// and CLI startup so Gemini artifacts join the unified conversation index.
//
//	registry.Register(geminiparser.New())
func New() *Parser {
	return &Parser{
		mu:         sync.Mutex{},
		discovered: make(map[string]discoveredArtifact),
	}
}

// Provider reports that this parser handles Gemini and Antigravity artifacts.
//
// All Antigravity CLI, Antigravity IDE, legacy overview, and standalone
// @google/gemini-cli conversations normalize under providerid.ProviderGemini.
//
//	provider := geminiparser.New().Provider()
//	fmt.Println(provider) // gemini
func (*Parser) Provider() providerid.Provider {
	return providerid.ProviderGemini
}

// Discover scans configured Gemini and Antigravity roots and returns
// deduplicated conversation candidates.
//
// Discovery inspects Antigravity SQLite trajectories, brain logs, legacy
// overview files, annotations, summary databases, and standalone Gemini CLI
// sessions without mutating any provider files.
//
//	candidates, err := parser.Discover(ctx, priorRecords)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(candidates))
func (parser *Parser) Discover(
	ctx context.Context,
	prior map[string]conversation.Record,
) ([]conversation.ScanCandidate, error) {
	return parser.discoverArtifacts(ctx, prior)
}

// DiscoverCached reuses the cached discovery contract for Gemini and
// Antigravity artifacts.
//
// Implementing CachedDiscoveryParser allows the conversation index to supply
// prior artifact stamps during incremental refreshes.
//
//	candidates, err := parser.DiscoverCached(ctx, prior, priorStamps)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(candidates))
func (parser *Parser) DiscoverCached(
	ctx context.Context,
	prior map[string]conversation.Record,
	_ map[string]conversation.FileStamp,
) ([]conversation.ScanCandidate, error) {
	return parser.discoverArtifacts(ctx, prior)
}

// ScanRecord reads lightweight header metadata for one discovered Gemini or
// Antigravity artifact and returns its normalized conversation record.
//
// Header scanning avoids reading full step payloads or tool outputs so steady
// state refreshes stay fast across large local stores.
//
//	record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp)
//	if ok {
//		fmt.Println(record.ID, record.Title)
//	}
func (parser *Parser) ScanRecord(
	path string,
	stamp conversation.FileStamp,
) (conversation.Record, bool) {
	item := parser.lookupOrInferArtifact(path, stamp)

	ctx, cancel := context.WithTimeout(context.Background(), readOpTimeout)
	defer cancel()

	switch item.Kind {
	case artifactKindTrajectoryDB:
		return parser.scanTrajectoryRecord(ctx, item, stamp)
	case artifactKindTranscript, artifactKindOverview:
		return scanBrainTranscriptRecord(item, stamp)
	case artifactKindCLISession:
		return scanCLISessionRecord(item, stamp)
	default:
		return emptyConversationRecord(), false
	}
}

// Stream yields normalized transcript messages from one Gemini or Antigravity
// artifact.
//
// Stream honors LoadOptions for system prompts, system messages, tool outputs,
// injected harness blocks, and harness strip tallies.
//
//	for msg, err := range parser.Stream(record.ArtifactPath, opts) {
//		if err != nil {
//			return err
//		}
//		fmt.Println(msg.Role, msg.Content)
//	}
func (parser *Parser) Stream(
	path string,
	opts conversation.LoadOptions,
) iter.Seq2[transcript.Message, error] {
	item := parser.lookupOrInferArtifact(
		path,
		conversation.FileStamp{
			Size:  0,
			Mtime: time.Time{},
		},
	)
	storeOpts := geministore.LoadOptions{
		IncludeSystemPrompts:  opts.IncludeSystemPrompts,
		IncludeSystemMessages: opts.IncludeSystemMessages,
		IncludeToolOutputs:    opts.IncludeToolOutputs,
		IncludeInjected:       opts.IncludeInjected,
		HarnessTally:          opts.HarnessTally,
	}

	switch item.Kind {
	case artifactKindTrajectoryDB:
		return streamTrajectoryDB(path, item.BrainDir, storeOpts)
	case artifactKindTranscript, artifactKindOverview:
		return geministore.StreamBrainTranscript(path, item.BrainDir, storeOpts)
	case artifactKindCLISession:
		return geministore.StreamGeminiCLISession(path, storeOpts)
	default:
		return func(func(transcript.Message, error) bool) {}
	}
}

func streamTrajectoryDB(
	dbPath string,
	brainDir string,
	opts geministore.LoadOptions,
) iter.Seq2[transcript.Message, error] {
	return func(yield func(transcript.Message, error) bool) {
		ctx, cancel := context.WithTimeout(context.Background(), readOpTimeout)
		defer cancel()

		messages, err := geministore.ReadTrajectoryConversation(ctx, dbPath, brainDir, opts)
		if err != nil {
			yield(emptyTranscriptMessage(), err)

			return
		}

		for _, msg := range messages {
			if !yield(msg, nil) {
				return
			}
		}
	}
}

func (parser *Parser) scanTrajectoryRecord(
	ctx context.Context,
	item discoveredArtifact,
	stamp conversation.FileStamp,
) (conversation.Record, bool) {
	header, err := geministore.ReadTrajectoryHeader(ctx, item.ArtifactPath)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.parser.scan_trajectory_failed",
			"concern",
			concern,
			"path",
			item.ArtifactPath,
			"err",
			err,
		)

		return emptyConversationRecord(), false
	}

	nativeID := firstNonEmpty(header.CascadeID, item.NativeID)
	if nativeID == "" {
		return emptyConversationRecord(), false
	}

	if header.ForkParentID != "" || header.TrajectoryID != "" {
		parser.recordTrajectoryLinks(item.ArtifactPath, header.TrajectoryID, header.ForkParentID)
	}

	workspace := firstNonEmpty(header.WorkspaceRoot, firstSliceValue(item.Summary.WorkspaceRoots))
	title := selectConversationTitle(
		item.Annotation.Title,
		item.Summary.Title,
		header.FirstUserPrompt,
		item.Summary.Preview,
		nativeID,
	)
	createdAt := firstNonZeroTime(header.CreatedAt, item.Summary.LastModifiedTime, stamp.Mtime)
	updatedAt := maxTime(stamp.Mtime, item.Summary.LastModifiedTime, createdAt)
	origin, lineage := resolveOriginAndLineage(
		item.Summary.ParentConversationID,
		item.SubagentParentID,
		item.Summary.NestingDepth,
		header.ForkParentID,
	)

	return conversation.Record{
		ID:              conversation.DerivedID(providerid.ProviderGemini, nativeID, ""),
		Provider:        providerid.ProviderGemini,
		NativeID:        nativeID,
		Selector:        "",
		Lineage:         lineage,
		Origin:          origin,
		Title:           title,
		TitleUncertain:  false,
		WorkspaceRoot:   workspace,
		ArtifactPath:    item.ArtifactPath,
		ArtifactKind:    string(artifactKindTrajectoryDB),
		Model:           header.Model,
		CreatedAt:       createdAt,
		UpdatedAt:       updatedAt,
		SizeBytes:       stamp.Size,
		Archived:        isArtifactArchived(item),
		LatestRequestID: header.LatestRequestID,
	}, true
}

func scanBrainTranscriptRecord(
	item discoveredArtifact,
	stamp conversation.FileStamp,
) (conversation.Record, bool) {
	header, err := geministore.ReadBrainTranscriptHeader(item.ArtifactPath)
	if err != nil {
		slog.Warn(
			"providers.gemini.parser.scan_brain_transcript_failed",
			"concern",
			concern,
			"path",
			item.ArtifactPath,
			"err",
			err,
		)

		return emptyConversationRecord(), false
	}

	nativeID := item.NativeID
	if nativeID == "" {
		return emptyConversationRecord(), false
	}

	workspace := firstSliceValue(item.Summary.WorkspaceRoots)
	title := selectConversationTitle(
		item.Annotation.Title,
		item.Summary.Title,
		header.FirstUserPrompt,
		item.Summary.Preview,
		nativeID,
	)
	createdAt := firstNonZeroTime(header.CreatedAt, item.Summary.LastModifiedTime, stamp.Mtime)
	updatedAt := maxTime(stamp.Mtime, item.Summary.LastModifiedTime, createdAt)
	origin, lineage := resolveOriginAndLineage(
		item.Summary.ParentConversationID,
		item.SubagentParentID,
		item.Summary.NestingDepth,
		"",
	)

	return conversation.Record{
		ID:              conversation.DerivedID(providerid.ProviderGemini, nativeID, ""),
		Provider:        providerid.ProviderGemini,
		NativeID:        nativeID,
		Selector:        "",
		Lineage:         lineage,
		Origin:          origin,
		Title:           title,
		TitleUncertain:  false,
		WorkspaceRoot:   workspace,
		ArtifactPath:    item.ArtifactPath,
		ArtifactKind:    string(item.Kind),
		Model:           header.Model,
		CreatedAt:       createdAt,
		UpdatedAt:       updatedAt,
		SizeBytes:       stamp.Size,
		Archived:        isArtifactArchived(item),
		LatestRequestID: "",
	}, true
}

func scanCLISessionRecord(
	item discoveredArtifact,
	stamp conversation.FileStamp,
) (conversation.Record, bool) {
	header, err := geministore.ReadGeminiCLISessionHeader(item.ArtifactPath)
	if err != nil {
		slog.Warn(
			"providers.gemini.parser.scan_cli_session_failed",
			"concern",
			concern,
			"path",
			item.ArtifactPath,
			"err",
			err,
		)

		return emptyConversationRecord(), false
	}

	nativeID := header.SessionID
	if nativeID == "" {
		base := filepath.Base(item.ArtifactPath)
		nativeID = strings.TrimSuffix(strings.TrimSuffix(base, ".jsonl"), ".json")
	}

	if nativeID == "" {
		return emptyConversationRecord(), false
	}

	title := selectConversationTitle("", "", header.FirstUserPrompt, "", nativeID)
	createdAt := firstNonZeroTime(header.CreatedAt, stamp.Mtime)
	updatedAt := maxTime(stamp.Mtime, header.UpdatedAt, createdAt)

	return conversation.Record{
		ID:              conversation.DerivedID(providerid.ProviderGemini, nativeID, ""),
		Provider:        providerid.ProviderGemini,
		NativeID:        nativeID,
		Selector:        "",
		Lineage:         nil,
		Origin:          conversation.OriginUser,
		Title:           title,
		TitleUncertain:  false,
		WorkspaceRoot:   header.WorkspaceRoot,
		ArtifactPath:    item.ArtifactPath,
		ArtifactKind:    string(artifactKindCLISession),
		Model:           header.Model,
		CreatedAt:       createdAt,
		UpdatedAt:       updatedAt,
		SizeBytes:       stamp.Size,
		Archived:        false,
		LatestRequestID: "",
	}, true
}

func (parser *Parser) lookupOrInferArtifact(
	path string,
	stamp conversation.FileStamp,
) discoveredArtifact {
	parser.mu.Lock()
	item, found := parser.discovered[path]
	parser.mu.Unlock()

	if found {
		return item
	}

	return inferArtifactFromPath(path, stamp)
}

func (parser *Parser) recordTrajectoryLinks(
	path string,
	trajectoryID string,
	forkParentID string,
) {
	parser.mu.Lock()
	defer parser.mu.Unlock()

	if item, exists := parser.discovered[path]; exists {
		if trajectoryID != "" {
			item.TrajectoryID = trajectoryID
		}

		if forkParentID != "" {
			item.ForkParentID = forkParentID
		}

		parser.discovered[path] = item
	}
}

func inferArtifactFromPath(path string, stamp conversation.FileStamp) discoveredArtifact {
	base := filepath.Base(path)
	cleanPath := filepath.Clean(path)

	switch {
	case strings.HasSuffix(base, ".db"):
		uuid := strings.TrimSuffix(base, ".db")
		rootDir := filepath.Dir(filepath.Dir(cleanPath))
		brainDir := filepath.Join(rootDir, "brain", uuid)

		return discoveredArtifact{
			NativeID:          uuid,
			TrajectoryID:      "",
			Kind:              artifactKindTrajectoryDB,
			ArtifactPath:      cleanPath,
			BrainDir:          brainDir,
			RootName:          filepath.Base(rootDir),
			DeduplicationRank: 0,
			Stamp:             stamp,
			Summary:           emptySummaryRow(),
			HasSummary:        false,
			Annotation:        geministore.AnnotationMetadata{Title: "", Archived: false},
			HasAnnotation:     false,
			SubagentParentID:  "",
			ForkParentID:      "",
		}
	case base == "overview.txt":
		brainDir := filepath.Dir(filepath.Dir(filepath.Dir(cleanPath)))

		return discoveredArtifact{
			NativeID:          filepath.Base(brainDir),
			TrajectoryID:      "",
			Kind:              artifactKindOverview,
			ArtifactPath:      cleanPath,
			BrainDir:          brainDir,
			RootName:          "",
			DeduplicationRank: 0,
			Stamp:             stamp,
			Summary:           emptySummaryRow(),
			HasSummary:        false,
			Annotation:        geministore.AnnotationMetadata{Title: "", Archived: false},
			HasAnnotation:     false,
			SubagentParentID:  "",
			ForkParentID:      "",
		}
	case base == "transcript_full.jsonl" || base == "transcript.jsonl":
		brainDir := filepath.Dir(filepath.Dir(filepath.Dir(cleanPath)))

		return discoveredArtifact{
			NativeID:          filepath.Base(brainDir),
			TrajectoryID:      "",
			Kind:              artifactKindTranscript,
			ArtifactPath:      cleanPath,
			BrainDir:          brainDir,
			RootName:          "",
			DeduplicationRank: 0,
			Stamp:             stamp,
			Summary:           emptySummaryRow(),
			HasSummary:        false,
			Annotation:        geministore.AnnotationMetadata{Title: "", Archived: false},
			HasAnnotation:     false,
			SubagentParentID:  "",
			ForkParentID:      "",
		}
	case strings.HasPrefix(base, "session-") &&
		(strings.HasSuffix(base, ".jsonl") || strings.HasSuffix(base, ".json")):
		return discoveredArtifact{
			NativeID:          "",
			TrajectoryID:      "",
			Kind:              artifactKindCLISession,
			ArtifactPath:      cleanPath,
			BrainDir:          "",
			RootName:          "gemini-cli",
			DeduplicationRank: 0,
			Stamp:             stamp,
			Summary:           emptySummaryRow(),
			HasSummary:        false,
			Annotation:        geministore.AnnotationMetadata{Title: "", Archived: false},
			HasAnnotation:     false,
			SubagentParentID:  "",
			ForkParentID:      "",
		}
	default:
		return emptyDiscoveredArtifact()
	}
}

func resolveOriginAndLineage(
	summaryParentID string,
	subagentParentID string,
	nestingDepth int,
	forkParentID string,
) (conversation.Origin, *conversation.Lineage) {
	spawnParent := firstNonEmpty(summaryParentID, subagentParentID)
	if spawnParent != "" || nestingDepth > 0 {
		var lineage *conversation.Lineage
		if spawnParent != "" {
			lineage = &conversation.Lineage{
				Kind:              conversation.ConversationLineageKindSpawn,
				ParentProvider:    providerid.ProviderGemini,
				ParentNativeID:    spawnParent,
				ParentMessageUUID: "",
			}
		}

		return conversation.OriginSubagent, lineage
	}

	if forkParentID != "" {
		return conversation.OriginUser, &conversation.Lineage{
			Kind:              conversation.ConversationLineageKindFork,
			ParentProvider:    providerid.ProviderGemini,
			ParentNativeID:    forkParentID,
			ParentMessageUUID: "",
		}
	}

	return conversation.OriginUser, nil
}

func selectConversationTitle(
	annotationTitle string,
	summaryTitle string,
	firstUserPrompt string,
	preview string,
	fallbackID string,
) string {
	for _, candidate := range []string{annotationTitle, summaryTitle, firstUserPrompt, preview} {
		normalized := normalizeTitleCandidate(candidate)
		if normalized != "" {
			return normalized
		}
	}

	return strings.TrimSpace(fallbackID)
}

func normalizeTitleCandidate(raw string) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if collapsed == "" {
		return ""
	}

	runes := []rune(collapsed)
	if len(runes) <= maxDerivedTitle {
		return collapsed
	}

	return strings.TrimSpace(string(runes[:ellipsisCutoffLen])) + ellipsisSuffix
}

func isArtifactArchived(item discoveredArtifact) bool {
	return (item.HasAnnotation && item.Annotation.Archived) ||
		(item.HasSummary && item.Summary.Archived)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			return trimmed
		}
	}

	return ""
}

func firstSliceValue(values []string) string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			return trimmed
		}
	}

	return ""
}

func firstNonZeroTime(values ...time.Time) time.Time {
	for _, value := range values {
		if !value.IsZero() {
			return value.UTC()
		}
	}

	return time.Time{}
}

func maxTime(values ...time.Time) time.Time {
	var best time.Time

	for _, value := range values {
		if value.After(best) {
			best = value.UTC()
		}
	}

	return best
}

func emptyConversationRecord() conversation.Record {
	var record conversation.Record

	return record
}

func emptyTranscriptMessage() transcript.Message {
	var msg transcript.Message

	return msg
}
