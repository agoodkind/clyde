package parser

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/providerid"
	geministore "goodkind.io/clyde/internal/providers/gemini/store"
)

const (
	uuidStringLength          = 36
	uuidDashIndexOne          = 8
	uuidDashIndexTwo          = 13
	uuidDashIndexThree        = 18
	uuidDashIndexFour         = 23
	maxMatchesBeforeAmbiguous = 2
)

// ResolveRequestID maps one Antigravity request ID, Google response ID, or
// trajectory UUID to the conversation that issued it.
//
// Bounded live lookups check the direct trajectory database inferred from a
// UUID prefix plus any known forked descendants; opt-in full scans search
// every Antigravity SQLite trajectory database across configured roots.
//
//	match, err := parser.ResolveRequestID(ctx, requestID, opts)
//	if err != nil {
//		return err
//	}
//	if match.Found {
//		fmt.Println(match.Record.ID)
//	}
func (parser *Parser) ResolveRequestID(
	ctx context.Context,
	requestID string,
	opts conversation.RequestLookupOptions,
) (conversation.RequestMatch, error) {
	trimmed := strings.TrimSpace(requestID)
	if trimmed == "" {
		return noRequestMatch(conversation.RequestNotFoundReasonNoMatchingConversation), nil
	}

	roots, err := geministore.ResolveStoreRootsFromEnv(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.parser.resolve_request_roots_failed",
			"concern",
			concern,
			"err",
			err,
		)

		return noRequestMatch(conversation.RequestNotFoundReasonInconclusive), fmt.Errorf(
			"resolve gemini store roots for request lookup: %w",
			err,
		)
	}

	dbByUUID := collectDeduplicatedTrajectoryDBs(roots.AntigravityRoots)
	if len(dbByUUID) == 0 {
		return noRequestMatch(conversation.RequestNotFoundReasonNotRetained), nil
	}

	if opts.AllowFullScan {
		return scanTrajectoryDBsForRequest(
			ctx,
			dbByUUID,
			trimmed,
			conversation.RequestOriginFullScan,
		), nil
	}

	bounded := parser.selectBoundedRequestCandidates(dbByUUID, trimmed)
	if len(bounded) == 0 {
		return noRequestMatch(conversation.RequestNotFoundReasonNotRetained), nil
	}

	match := scanTrajectoryDBsForRequest(ctx, bounded, trimmed, conversation.RequestOriginLive)
	if !match.Found && match.Reason == conversation.RequestNotFoundReasonNoMatchingConversation {
		match.Reason = conversation.RequestNotFoundReasonNotRetained
	}

	return match, nil
}

func collectDeduplicatedTrajectoryDBs(roots []geministore.AntigravityRoot) map[string]string {
	byUUID := make(map[string]discoveredArtifact)

	for _, root := range roots {
		dbPaths := listTrajectoryDBPaths(root.ConversationsDir)
		for uuid, dbPath := range dbPaths {
			storeStamp, exists, err := geministore.ReadDatabaseStamp(dbPath)
			if err != nil || !exists {
				continue
			}

			candidate := discoveredArtifact{
				NativeID:          uuid,
				TrajectoryID:      "",
				Kind:              artifactKindTrajectoryDB,
				ArtifactPath:      dbPath,
				BrainDir:          "",
				RootName:          root.Name,
				DeduplicationRank: root.DeduplicationRank,
				Stamp: conversation.FileStamp{
					Size:  storeStamp.Size,
					Mtime: storeStamp.Mtime,
				},
				Summary:          emptySummaryRow(),
				HasSummary:       false,
				Annotation:       geministore.AnnotationMetadata{Title: "", Archived: false},
				HasAnnotation:    false,
				SubagentParentID: "",
				ForkParentID:     "",
			}
			existing, found := byUUID[uuid]
			if !found || preferArtifact(candidate, existing) {
				byUUID[uuid] = candidate
			}
		}
	}

	paths := make(map[string]string, len(byUUID))
	for uuid, item := range byUUID {
		paths[uuid] = item.ArtifactPath
	}

	return paths
}

func (parser *Parser) selectBoundedRequestCandidates(
	dbByUUID map[string]string,
	requestID string,
) map[string]string {
	baseUUID := extractUUIDPrefix(requestID)
	if baseUUID == "" {
		return nil
	}

	candidates := make(map[string]string)
	queue := make([]string, 0, maxMatchesBeforeAmbiguous)

	if dbPath, ok := dbByUUID[baseUUID]; ok {
		candidates[baseUUID] = dbPath
		queue = append(queue, baseUUID)
	}

	forkChildren := parser.collectTrajectorySeedsAndForks(baseUUID, dbByUUID, candidates, &queue)

	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]

		for _, childID := range forkChildren[parent] {
			if _, seen := candidates[childID]; seen {
				continue
			}

			if dbPath, ok := dbByUUID[childID]; ok {
				candidates[childID] = dbPath
				queue = append(queue, childID)
			}
		}
	}

	return candidates
}

func (parser *Parser) collectTrajectorySeedsAndForks(
	baseUUID string,
	dbByUUID map[string]string,
	candidates map[string]string,
	queue *[]string,
) map[string][]string {
	parser.mu.Lock()
	defer parser.mu.Unlock()

	forkChildren := make(map[string][]string)

	for _, item := range parser.discovered {
		if item.Kind != artifactKindTrajectoryDB {
			continue
		}

		if item.TrajectoryID == baseUUID {
			if dbPath, ok := dbByUUID[item.NativeID]; ok {
				if _, seen := candidates[item.NativeID]; !seen {
					candidates[item.NativeID] = dbPath
					*queue = append(*queue, item.NativeID)
				}
			}
		}

		if item.ForkParentID != "" {
			forkChildren[item.ForkParentID] = append(forkChildren[item.ForkParentID], item.NativeID)
		}
	}

	return forkChildren
}

func scanTrajectoryDBsForRequest(
	ctx context.Context,
	dbByUUID map[string]string,
	requestID string,
	origin conversation.RequestOrigin,
) conversation.RequestMatch {
	uuids := make([]string, 0, len(dbByUUID))
	for uuid := range dbByUUID {
		uuids = append(uuids, uuid)
	}

	sort.Strings(uuids)

	matches := make([]string, 0, maxMatchesBeforeAmbiguous)
	hadError := false

	for _, uuid := range uuids {
		matched, err := geministore.MatchRequestIDInTrajectoryDB(ctx, dbByUUID[uuid], requestID)
		if err != nil {
			hadError = true

			continue
		}

		if matched {
			matches = append(matches, uuid)
			if len(matches) > 1 {
				return noRequestMatch(conversation.RequestNotFoundReasonAmbiguousConversation)
			}
		}
	}

	// An unreadable candidate database outranks a single match because that
	// unread database might be a fork carrying the same pre-fork request ID.
	// Returning Found: true would risk returning one copy of an ambiguous ID.
	if hadError {
		return noRequestMatch(conversation.RequestNotFoundReasonInconclusive)
	}

	if len(matches) == 1 {
		return conversation.RequestMatch{
			Found:                true,
			Provider:             providerid.ProviderGemini,
			NativeConversationID: matches[0],
			Origin:               origin,
			Reason:               conversation.RequestNotFoundReasonUnspecified,
		}
	}

	return noRequestMatch(conversation.RequestNotFoundReasonNoMatchingConversation)
}

func extractUUIDPrefix(requestID string) string {
	if len(requestID) < uuidStringLength {
		return ""
	}

	prefix := requestID[:uuidStringLength]
	for index, char := range prefix {
		switch index {
		case uuidDashIndexOne, uuidDashIndexTwo, uuidDashIndexThree, uuidDashIndexFour:
			if char != '-' {
				return ""
			}
		default:
			if !isHexChar(char) {
				return ""
			}
		}
	}

	if len(requestID) == uuidStringLength || requestID[uuidStringLength] == '-' {
		return prefix
	}

	return ""
}

func isHexChar(char rune) bool {
	return (char >= '0' && char <= '9') ||
		(char >= 'a' && char <= 'f') ||
		(char >= 'A' && char <= 'F')
}

func noRequestMatch(reason conversation.RequestNotFoundReason) conversation.RequestMatch {
	return conversation.RequestMatch{
		Found:                false,
		Provider:             providerid.ProviderUnspecified,
		NativeConversationID: "",
		Origin:               conversation.RequestOriginUnspecified,
		Reason:               reason,
	}
}
