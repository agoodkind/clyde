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
	if dbPath, ok := dbByUUID[baseUUID]; ok {
		candidates[baseUUID] = dbPath
	}

	parser.mu.Lock()
	for _, item := range parser.discovered {
		if item.Kind != artifactKindTrajectoryDB || item.ForkParentID != baseUUID {
			continue
		}

		if dbPath, ok := dbByUUID[item.NativeID]; ok {
			candidates[item.NativeID] = dbPath
		}
	}

	parser.mu.Unlock()

	return candidates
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

	if len(matches) == 1 {
		return conversation.RequestMatch{
			Found:                true,
			Provider:             providerid.ProviderGemini,
			NativeConversationID: matches[0],
			Origin:               origin,
			Reason:               conversation.RequestNotFoundReasonUnspecified,
		}
	}

	if hadError {
		return noRequestMatch(conversation.RequestNotFoundReasonInconclusive)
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
