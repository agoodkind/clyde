package parser

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"goodkind.io/clyde/internal/conversation"
	geministore "goodkind.io/clyde/internal/providers/gemini/store"
)

type artifactKind string

const (
	artifactKindTrajectoryDB artifactKind = geministore.ArtifactKindTrajectoryDB
	artifactKindTranscript   artifactKind = geministore.ArtifactKindTranscript
	artifactKindOverview     artifactKind = geministore.ArtifactKindOverview
	artifactKindCLISession   artifactKind = geministore.ArtifactKindCLISession
)

const (
	rankTrajectoryDB = 3
	rankTranscript   = 2
	rankOverview     = 1
)

type discoveredArtifact struct {
	NativeID          string
	TrajectoryID      string
	Kind              artifactKind
	ArtifactPath      string
	BrainDir          string
	RootName          string
	DeduplicationRank int
	Stamp             conversation.FileStamp
	Summary           geministore.SummaryRow
	HasSummary        bool
	Annotation        geministore.AnnotationMetadata
	HasAnnotation     bool
	SubagentParentID  string
	ForkParentID      string
}

func (parser *Parser) discoverArtifacts(
	ctx context.Context,
	prior map[string]conversation.Record,
) ([]conversation.ScanCandidate, error) {
	roots, err := geministore.ResolveStoreRootsFromEnv(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.parser.resolve_roots_failed",
			"concern",
			concern,
			"err",
			err,
		)

		return nil, fmt.Errorf("resolve gemini store roots: %w", err)
	}

	byUUID := make(map[string]discoveredArtifact)
	subagentParents := make(map[string]string)

	for _, root := range roots.AntigravityRoots {
		discoverAntigravityRoot(ctx, root, byUUID, subagentParents)
	}

	parser.mu.Lock()
	previousDiscovered := parser.discovered
	parser.mu.Unlock()

	discovered := make(map[string]discoveredArtifact, len(byUUID))
	for uuid, item := range byUUID {
		if item.SubagentParentID == "" {
			if parentID, ok := subagentParents[uuid]; ok {
				item.SubagentParentID = parentID
			}
		}

		carryForwardLinks(&item, previousDiscovered, prior)
		discovered[item.ArtifactPath] = item
	}

	discoverGeminiCLISessions(roots.GeminiCLITmpDir, discovered)

	parser.mu.Lock()
	parser.discovered = discovered
	parser.mu.Unlock()

	candidates := make([]conversation.ScanCandidate, 0, len(discovered))
	for _, item := range discovered {
		candidates = append(
			candidates,
			conversation.ScanCandidate{
				Path:            item.ArtifactPath,
				Selector:        "",
				Stamp:           item.Stamp,
				MetadataChanged: metadataChangedFromPrior(item, prior),
			},
		)
	}

	sort.Slice(
		candidates,
		func(left int, right int) bool {
			return candidates[left].Path < candidates[right].Path
		},
	)

	return candidates, nil
}

func discoverAntigravityRoot(
	ctx context.Context,
	root geministore.AntigravityRoot,
	byUUID map[string]discoveredArtifact,
	subagentParents map[string]string,
) {
	summaries, err := geministore.ReadConversationSummaries(ctx, root.SummariesDBPath)
	if err != nil {
		slog.DebugContext(
			ctx,
			"providers.gemini.parser.summaries_read_failed",
			"concern",
			concern,
			"path",
			root.SummariesDBPath,
			"err",
			err,
		)
		summaries = map[string]geministore.SummaryRow{}
	}

	dbPaths := listTrajectoryDBPaths(root.ConversationsDir)
	brainDirs := listBrainDirectories(root.BrainDir)

	allUUIDs := make(map[string]struct{}, len(dbPaths)+len(brainDirs))
	for uuid := range dbPaths {
		allUUIDs[uuid] = struct{}{}
	}

	for uuid, brainDir := range brainDirs {
		allUUIDs[uuid] = struct{}{}
		collectSubagentParents(uuid, brainDir, subagentParents)
	}

	for uuid := range allUUIDs {
		candidate, built := buildAntigravityCandidate(
			root,
			uuid,
			dbPaths[uuid],
			brainDirs[uuid],
			summaries,
		)
		if !built {
			continue
		}

		existing, exists := byUUID[uuid]
		if !exists || preferArtifact(candidate, existing) {
			byUUID[uuid] = candidate
		}
	}
}

func listTrajectoryDBPaths(conversationsDir string) map[string]string {
	entries, err := os.ReadDir(conversationsDir)
	if err != nil {
		return map[string]string{}
	}

	paths := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		if !strings.HasSuffix(name, ".db") {
			continue
		}

		uuid := strings.TrimSuffix(name, ".db")
		if uuid == "" {
			continue
		}

		paths[uuid] = filepath.Join(conversationsDir, name)
	}

	return paths
}

func listBrainDirectories(brainRoot string) map[string]string {
	entries, err := os.ReadDir(brainRoot)
	if err != nil {
		return map[string]string{}
	}

	dirs := make(map[string]string, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "tempmediaStorage" {
			continue
		}

		dirs[name] = filepath.Join(brainRoot, name)
	}

	return dirs
}

func collectSubagentParents(
	parentUUID string,
	brainDir string,
	subagentParents map[string]string,
) {
	descriptors, err := geministore.ReadSubagentDescriptors(brainDir)
	if err != nil {
		return
	}

	for _, desc := range descriptors {
		childID := strings.TrimSpace(desc.ConversationID)
		if childID != "" && childID != parentUUID {
			if _, exists := subagentParents[childID]; !exists {
				subagentParents[childID] = parentUUID
			}
		}
	}
}

func buildAntigravityCandidate(
	root geministore.AntigravityRoot,
	uuid string,
	dbPath string,
	brainDir string,
	summaries map[string]geministore.SummaryRow,
) (discoveredArtifact, bool) {
	kind, artifactPath, stamp, ok := selectAntigravityArtifact(dbPath, brainDir)
	if !ok {
		return emptyDiscoveredArtifact(), false
	}

	summary, hasSummary := summaries[uuid]
	annotationPath := filepath.Join(root.AnnotationsDir, uuid+".pbtxt")
	annotation, hasAnnotation, _ := geministore.ReadAnnotationFile(annotationPath)

	return discoveredArtifact{
		NativeID:          uuid,
		TrajectoryID:      "",
		Kind:              kind,
		ArtifactPath:      artifactPath,
		BrainDir:          brainDir,
		RootName:          root.Name,
		DeduplicationRank: root.DeduplicationRank,
		Stamp:             stamp,
		Summary:           summary,
		HasSummary:        hasSummary,
		Annotation:        annotation,
		HasAnnotation:     hasAnnotation,
		SubagentParentID:  "",
		ForkParentID:      "",
	}, true
}

func selectAntigravityArtifact(
	dbPath string,
	brainDir string,
) (artifactKind, string, conversation.FileStamp, bool) {
	if dbPath != "" {
		storeStamp, exists, err := geministore.ReadDatabaseStamp(dbPath)
		if err == nil && exists && storeStamp.Size > 0 {
			return artifactKindTrajectoryDB, dbPath, conversation.FileStamp{
				Size:  storeStamp.Size,
				Mtime: storeStamp.Mtime,
			}, true
		}
	}

	if brainDir == "" {
		return "", "", conversation.FileStamp{Size: 0, Mtime: time.Time{}}, false
	}

	logCandidates := []struct {
		relPath string
		kind    artifactKind
	}{
		{
			relPath: filepath.Join(".system_generated", "logs", "transcript_full.jsonl"),
			kind:    artifactKindTranscript,
		},
		{
			relPath: filepath.Join(".system_generated", "logs", "transcript.jsonl"),
			kind:    artifactKindTranscript,
		},
		{
			relPath: filepath.Join(".system_generated", "logs", "overview.txt"),
			kind:    artifactKindOverview,
		},
	}

	for _, candidate := range logCandidates {
		fullPath := filepath.Join(brainDir, candidate.relPath)
		info, err := os.Stat(fullPath)
		if err == nil && !info.IsDir() && info.Size() > 0 {
			return candidate.kind, fullPath, conversation.FileStamp{
				Size:  info.Size(),
				Mtime: info.ModTime(),
			}, true
		}
	}

	return "", "", conversation.FileStamp{Size: 0, Mtime: time.Time{}}, false
}

func preferArtifact(candidate discoveredArtifact, existing discoveredArtifact) bool {
	candRank := artifactKindRank(candidate.Kind)
	existRank := artifactKindRank(existing.Kind)
	if candRank != existRank {
		return candRank > existRank
	}

	if candidate.Stamp.Size != existing.Stamp.Size {
		return candidate.Stamp.Size > existing.Stamp.Size
	}

	if !candidate.Stamp.Mtime.Equal(existing.Stamp.Mtime) {
		return candidate.Stamp.Mtime.After(existing.Stamp.Mtime)
	}

	return candidate.DeduplicationRank < existing.DeduplicationRank
}

func artifactKindRank(kind artifactKind) int {
	switch kind {
	case artifactKindTrajectoryDB:
		return rankTrajectoryDB
	case artifactKindTranscript:
		return rankTranscript
	case artifactKindOverview:
		return rankOverview
	case artifactKindCLISession:
		return 0
	default:
		return 0
	}
}

func discoverGeminiCLISessions(
	tmpDir string,
	discovered map[string]discoveredArtifact,
) {
	projectEntries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}

	for _, projectEntry := range projectEntries {
		if !projectEntry.IsDir() {
			continue
		}

		chatsDir := filepath.Join(tmpDir, projectEntry.Name(), "chats")
		chatEntries, readErr := os.ReadDir(chatsDir)
		if readErr != nil {
			continue
		}

		byStem := make(map[string]discoveredArtifact)

		for _, chatEntry := range chatEntries {
			if chatEntry.IsDir() {
				continue
			}

			name := chatEntry.Name()
			if !strings.HasPrefix(name, "session-") {
				continue
			}

			isJSONL := strings.HasSuffix(name, ".jsonl")
			isJSON := strings.HasSuffix(name, ".json")
			if !isJSONL && !isJSON {
				continue
			}

			fullPath := filepath.Join(chatsDir, name)
			info, statErr := chatEntry.Info()
			if statErr != nil || info.Size() == 0 {
				continue
			}

			stem := strings.TrimSuffix(strings.TrimSuffix(name, ".jsonl"), ".json")
			candidate := discoveredArtifact{
				NativeID:          "",
				TrajectoryID:      "",
				Kind:              artifactKindCLISession,
				ArtifactPath:      fullPath,
				BrainDir:          "",
				RootName:          "gemini-cli",
				DeduplicationRank: 0,
				Stamp: conversation.FileStamp{
					Size:  info.Size(),
					Mtime: info.ModTime(),
				},
				Summary:          emptySummaryRow(),
				HasSummary:       false,
				Annotation:       geministore.AnnotationMetadata{Title: "", Archived: false},
				HasAnnotation:    false,
				SubagentParentID: "",
				ForkParentID:     "",
			}
			existing, exists := byStem[stem]
			if !exists || (isJSONL && strings.HasSuffix(existing.ArtifactPath, ".json")) {
				byStem[stem] = candidate
			}
		}

		for _, item := range byStem {
			discovered[item.ArtifactPath] = item
		}
	}
}

func metadataChangedFromPrior(
	item discoveredArtifact,
	prior map[string]conversation.Record,
) bool {
	if prior == nil {
		return false
	}

	prev, exists := prior[item.ArtifactPath]
	if !exists {
		return false
	}

	wantArchived := (item.HasAnnotation && item.Annotation.Archived) ||
		(item.HasSummary && item.Summary.Archived)
	if prev.Archived != wantArchived {
		return true
	}

	if item.HasAnnotation && item.Annotation.Title != "" && prev.Title != item.Annotation.Title {
		return true
	}

	wantParent := firstNonEmpty(item.Summary.ParentConversationID, item.SubagentParentID)
	if wantParent != "" {
		if prev.Origin != conversation.OriginSubagent {
			return true
		}

		if prev.Lineage == nil || prev.Lineage.ParentNativeID != wantParent {
			return true
		}
	}

	return false
}

func carryForwardLinks(
	item *discoveredArtifact,
	previous map[string]discoveredArtifact,
	prior map[string]conversation.Record,
) {
	if prevItem, exists := previous[item.ArtifactPath]; exists {
		if item.ForkParentID == "" {
			item.ForkParentID = prevItem.ForkParentID
		}

		if item.TrajectoryID == "" {
			item.TrajectoryID = prevItem.TrajectoryID
		}
	}

	if item.ForkParentID == "" && prior != nil {
		if prevRec, exists := prior[item.ArtifactPath]; exists &&
			prevRec.Lineage != nil &&
			prevRec.Lineage.Kind == conversation.ConversationLineageKindFork {
			item.ForkParentID = prevRec.Lineage.ParentNativeID
		}
	}
}

func emptyDiscoveredArtifact() discoveredArtifact {
	return discoveredArtifact{
		NativeID:          "",
		TrajectoryID:      "",
		Kind:              "",
		ArtifactPath:      "",
		BrainDir:          "",
		RootName:          "",
		DeduplicationRank: 0,
		Stamp:             conversation.FileStamp{Size: 0, Mtime: time.Time{}},
		Summary:           emptySummaryRow(),
		HasSummary:        false,
		Annotation:        geministore.AnnotationMetadata{Title: "", Archived: false},
		HasAnnotation:     false,
		SubagentParentID:  "",
		ForkParentID:      "",
	}
}

func emptySummaryRow() geministore.SummaryRow {
	var row geministore.SummaryRow

	return row
}
