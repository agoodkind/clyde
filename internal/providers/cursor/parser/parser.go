// Package parser wires Cursor transcript and SQLite artifacts into Clyde's
// conversation index.
package parser

import (
	"context"
	"database/sql"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/dirwalk"
	"goodkind.io/clyde/internal/providerid"
	cursorjsonl "goodkind.io/clyde/internal/providers/cursor/jsonl"
	cursorstore "goodkind.io/clyde/internal/providers/cursor/store"
	"goodkind.io/clyde/internal/transcript"
)

const (
	concern                        = "providers.cursor.parser"
	artifactKindCursorAgent        = "cursor_agent_transcript"
	artifactKindCursorComposer     = "cursor_composer"
	artifactKindCursorBackground   = "cursor_background_composer"
	artifactKindCursorLegacyChat   = "cursor_legacy_chat"
	discoveredKindJSONL            = "jsonl"
	discoveredKindComposer         = "composer"
	discoveredKindLegacy           = "legacy"
	discoveredKindCheckpoint       = "checkpoint"
	checkpointPrefix               = "cursor-checkpoint://"
	resolveLookupTimeout           = 5 * time.Second
	untitledCursorConversationText = "Untitled Cursor Conversation"
	untitledCursorChatText         = "Untitled Cursor Chat"
	maxTitleRunes                  = 80
)

type discoveredArtifact struct {
	Kind           string
	Path           string
	ConversationID string
	ProjectKey     string
	// Origin is decided during Discover, once the resume-link index over every
	// parent transcript is complete, so a record's origin never depends on the
	// order candidates are scanned in.
	Origin conversation.Origin
	// ParentConversationID is the id of the conversation that owns a subagent
	// transcript: the id the provider stated in a resume link when there is one,
	// otherwise the containing directory.
	ParentConversationID string
	RootDir              string
	ComposerID           string
	ComposerHeader       cursorstore.ComposerHeader
	ComposerInfo         cursorstore.ComposerMetadata
	HasInfo              bool
	// MetadataComplete reports that every store a composer's metadata is drawn
	// from could be read. When it is false, a record built here would state an
	// absence that was never established, so PriorRecord answers instead wherever
	// the index already held one.
	MetadataComplete bool
	PriorRecord      conversation.Record
	HasPriorRecord   bool
	IsBackground     bool
	LegacyTab        cursorstore.LegacyChatTab
	WorkspaceRoot    string
	TranscriptHeader *cursorjsonl.TranscriptHeader
	LatestRequestID  string
	GrokSession      grokSessionMetadata
	GrokProject      bool
}

func (artifact discoveredArtifact) readTranscriptHeader() (cursorjsonl.TranscriptHeader, error) {
	if artifact.TranscriptHeader != nil {
		return *artifact.TranscriptHeader, nil
	}

	header, err := cursorjsonl.ScanHeader(artifact.Path)
	if err != nil {
		slog.Warn(
			"providers.cursor.parser.scan_header_failed",
			"concern",
			concern,
			"path",
			artifact.Path,
			"err",
			err,
		)

		return header, fmt.Errorf("scan cursor transcript header: %w", err)
	}

	return header, nil
}

// Parser discovers Cursor conversation artifacts and caches the rows needed by
// later raw discovery stages.
type Parser struct {
	mu         sync.Mutex
	discovered map[string]discoveredArtifact
	// resumeLinks remembers each parent transcript's extracted resume links
	// against the file state they were read from, so an unchanged parent is never
	// re-read on a later refresh.
	resumeLinks map[string]resumeLinkCacheEntry
	// composerStamps remembers the stamp each composer was last given, so a pass
	// that cannot read a chat's bubbles can hand back the same stamp instead of
	// dropping the chat. The scan's prior records cannot serve. A composer record
	// stores no size, and rebuilding a stamp from one would invent a size the chat
	// never had.
	composerStamps map[string]conversation.FileStamp
	// grokMetadataFiles stores the metadata of the last Discover for each Grok
	// Build session database path.
	grokMetadataFiles map[string]grokMetadataFile
	// readGrokMetadata reads the content of one metadata file.
	readGrokMetadata func(string) ([]byte, error)
	// directories reuses the listings of unchanged transcript directories.
	directories *dirwalk.Cache
}

var (
	_ conversation.Parser                = (*Parser)(nil)
	_ conversation.CachedDiscoveryParser = (*Parser)(nil)
)

// New returns a Cursor conversation parser.
func New() *Parser {
	return &Parser{
		mu:                sync.Mutex{},
		discovered:        make(map[string]discoveredArtifact),
		resumeLinks:       make(map[string]resumeLinkCacheEntry),
		composerStamps:    make(map[string]conversation.FileStamp),
		grokMetadataFiles: make(map[string]grokMetadataFile),
		readGrokMetadata:  os.ReadFile,
		directories:       cursorjsonl.NewDirectoryCache(),
	}
}

// Provider reports that this parser handles Cursor artifacts.
func (*Parser) Provider() providerid.Provider {
	return providerid.ProviderCursor
}

// Discover resolves local Cursor transcript and SQLite data roots, then returns
// scan candidates for modern JSONL transcripts, composers, and legacy chats.
func (p *Parser) Discover(
	ctx context.Context,
	prior map[string]conversation.Record,
) ([]conversation.ScanCandidate, error) {
	return p.discover(ctx, prior, nil, false)
}

// DiscoverCached reuses the prior scan's provider input stamps when Cursor's
// files and stores have not changed. The normal Parser contract remains useful
// to callers that do not retain scan stamps.
func (p *Parser) DiscoverCached(
	ctx context.Context,
	prior map[string]conversation.Record,
	priorStamps map[string]conversation.FileStamp,
) ([]conversation.ScanCandidate, error) {
	return p.discover(ctx, prior, priorStamps, true)
}

func (p *Parser) discover(
	ctx context.Context,
	prior map[string]conversation.Record,
	priorStamps map[string]conversation.FileStamp,
	useCheckpoints bool,
) ([]conversation.ScanCandidate, error) {
	candidates := make([]conversation.ScanCandidate, 0)
	discovered := make(map[string]discoveredArtifact)
	seenConversationIDs := make(map[string]bool)
	jsonlPathsByConversationID := make(map[string][]string)

	jsonlCandidates, err := p.discoverJSONL(
		ctx,
		prior,
		priorStamps,
		discovered,
		seenConversationIDs,
		jsonlPathsByConversationID,
	)
	if err != nil {
		return nil, err
	}

	candidates = append(candidates, jsonlCandidates...)

	grokCandidates, grokArtifacts, err := p.discoverGrokSessions(ctx)
	if err != nil {
		return nil, err
	}

	maps.Copy(discovered, grokArtifacts)

	if priorStamps != nil && !grokSessionRequiresFullDiscovery(prior, grokArtifacts) {
		if cachedCandidates, sourceCandidates, ok := p.discoverCachedSQLite(
			ctx,
			prior,
			priorStamps,
			discovered,
			seenConversationIDs,
		); ok {
			candidates = append(candidates, cachedCandidates...)
			candidates = append(candidates, sourceCandidates...)

			candidates = keepLatestGrokSessions(candidates, grokCandidates, discovered, prior)

			return p.finishDiscovery(candidates, prior, discovered)
		}
	}

	p.mu.Lock()
	composerStamps := p.composerStamps
	p.mu.Unlock()
	sqliteCandidates, sqliteGlobalReadFailed, err := discoverSQLite(
		ctx,
		composerStamps,
		prior,
		discovered,
		seenConversationIDs,
		jsonlPathsByConversationID,
	)
	if err != nil {
		return nil, err
	}

	candidates = append(candidates, sqliteCandidates...)
	// A failed global read keeps the prior request IDs for JSONL records in this
	// pass. Source checkpoints are skipped in that case. The next DiscoverCached
	// pass finds no matching checkpoints and runs a full discovery, which reads
	// the composer headers again.
	if useCheckpoints && !sqliteGlobalReadFailed {
		candidates = append(candidates, p.sourceCheckpointCandidates(ctx)...)
	}

	candidates = keepLatestGrokSessions(candidates, grokCandidates, discovered, prior)

	return p.finishDiscovery(candidates, prior, discovered)
}

// ScanRecord turns one discovered Cursor artifact into a derived Clyde record
// without streaming the full transcript.
//
// A modern JSONL record takes its origin and parent from the values that Discover
// resolved. Classification needs the resume-link index over every parent
// transcript, and that index is complete only after Discover returns.
//
// Cursor writes no origin marker inside a transcript. A subagent transcript has
// the same top-level keys as its parent, and it does not name an agent or a
// parent. Classification therefore rests on path shape, corroborated by the
// resume link where one exists. Cursor also writes a dispatched conversation's
// transcript twice: once under the dispatching conversation's subagents/
// directory, and once as a top-level twin named by the same uuid. A top-level
// transcript with a subagents/ twin of the same uuid in the same project is the
// dispatched conversation itself and classifies as a subagent. A future Cursor
// layout change would silently reclassify these as user conversations. Discover
// logs any unexpected resume link as a warning.
//
// IsBackground is deliberately not read as an origin: a background composer is an
// agent the person started, not one a conversation dispatched.
//
// A composer's origin comes from the subagent flag Cursor writes beside it, which
// is a statement rather than an inference and so is trusted where the transcript
// path's shape is only corroborated. A composer with no metadata row stays at
// [conversation.OriginUnspecified] rather than being called the person's own,
// because nothing said either way. Legacy chats predate the flag and stay
// unspecified too, which is ingested rather than hidden.
func (p *Parser) ScanRecord(path string, stamp conversation.FileStamp) (conversation.Record, bool) {
	discovered, err := p.resolveDiscovered(path)
	if err != nil {
		slog.Warn(
			"providers.cursor.parser.scan_resolve_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return emptyRecord(), false
	}

	switch discovered.Kind {
	case discoveredKindGrok:
		return grokBuildRecord(discovered, stamp), true
	case discoveredKindJSONL:
		return scanCursorJSONLRecord(discovered, path, stamp)
	case discoveredKindComposer:
		if !discovered.MetadataComplete && discovered.HasPriorRecord {
			// A store that could not be read established nothing, and the record
			// built below would state an empty workspace, no archive, and no origin
			// as though it had. The scan rebuilds its whole record set from this
			// pass. That record would replace a good one, and because the chat's
			// own artifact has not changed, no later event would prompt a correction.
			// The record already held is the better answer until the store reads.
			return discovered.PriorRecord, true
		}

		header := discovered.ComposerHeader
		workspaceTitle := ""
		workspaceRoot := ""
		archived := false
		origin := conversation.OriginUnspecified
		if discovered.HasInfo {
			workspaceTitle = discovered.ComposerInfo.Name
			workspaceRoot = discovered.ComposerInfo.WorkspaceRoot
			archived = discovered.ComposerInfo.Archived
			origin = composerOrigin(discovered.ComposerInfo.Subagent)
		}

		return conversation.Record{
			ID: conversation.DerivedID(
				providerid.ProviderCursor,
				discovered.ComposerID,
				path,
			),
			Provider: providerid.ProviderCursor,
			NativeID: discovered.ComposerID,
			Selector: "",
			Lineage:  nil,
			Origin:   origin,
			Title: firstNonEmptyString(
				header.Name,
				workspaceTitle,
				untitledCursorConversationText,
			),
			TitleUncertain: false,
			WorkspaceRoot:  workspaceRoot,
			ArtifactPath:   path,
			ArtifactKind:   composerArtifactKind(discovered.IsBackground),
			Model:          "",
			CreatedAt:      msToTime(header.CreatedAt),
			UpdatedAt:      composerUpdatedAt(header),
			SizeBytes:      0,
			Archived:       archived,
			// The chat header the scan already read stores the request id of the
			// chat's latest turn. Recording it here costs no extra read. Earlier
			// requests are not in the header and resolve through the live lookup.
			LatestRequestID: header.LatestChatGenerationUUID,
		}, true
	case discoveredKindLegacy:
		tab := discovered.LegacyTab
		virtualPath, err := ParseVirtualPath(path)
		if err != nil {
			return emptyRecord(), false
		}

		legacyConversationID := virtualPath.ID

		return conversation.Record{
			ID: conversation.DerivedID(
				providerid.ProviderCursor,
				legacyConversationID,
				path,
			),
			Provider:       providerid.ProviderCursor,
			NativeID:       legacyConversationID,
			Selector:       "",
			Lineage:        nil,
			Origin:         conversation.OriginUnspecified,
			Title:          firstNonEmptyString(tab.ChatTitle, untitledCursorChatText),
			TitleUncertain: false,
			WorkspaceRoot:  discovered.WorkspaceRoot,
			ArtifactPath:   path,
			ArtifactKind:   artifactKindCursorLegacyChat,
			Model:          "",
			CreatedAt:      stamp.Mtime,
			UpdatedAt:      stamp.Mtime,
			SizeBytes:      0,
			Archived:       false,
			// Cursor's legacy chat panel records no request id.
			LatestRequestID: "",
		}, true
	default:
		return emptyRecord(), false
	}
}

func scanCursorJSONLRecord(
	discovered discoveredArtifact,
	path string,
	stamp conversation.FileStamp,
) (conversation.Record, bool) {
	header, err := discovered.readTranscriptHeader()
	if err != nil {
		slog.Warn(
			"providers.cursor.parser.scan_header_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return emptyRecord(), false
	}

	if header.FirstUserTextUncertain {
		// The scan skipped a record it could not decode before settling on this
		// text. The title is the earliest user message Clyde could read, not the
		// conversation's first. The record stores that flag, but the daemon's wire
		// record has no such field, and the CLI and MCP listings do not show it.
		// The flag is visible inside the daemon and in this warning.
		slog.Warn(
			"providers.cursor.parser.title_from_incomplete_header",
			"concern",
			concern,
			"path",
			path,
			"conversation_id",
			discovered.ConversationID,
		)
	}

	return conversation.Record{
		ID: conversation.DerivedID(
			providerid.ProviderCursor,
			discovered.ConversationID,
			path,
		),
		Provider: providerid.ProviderCursor,
		NativeID: discovered.ConversationID,
		Selector: "",
		Lineage:  cursorSpawnLineage(discovered.ParentConversationID),
		Origin:   discovered.Origin,
		Title: firstNonEmptyString(
			truncateTitle(header.FirstUserText),
			untitledCursorConversationText,
		),
		TitleUncertain: header.FirstUserTextUncertain,
		WorkspaceRoot:  cursorjsonl.WorkspacePathFromProjectKey(discovered.ProjectKey),
		ArtifactPath:   path,
		ArtifactKind:   artifactKindCursorAgent,
		Model:          "",
		CreatedAt:      stamp.Mtime,
		UpdatedAt:      stamp.Mtime,
		SizeBytes:      stamp.Size,
		Archived:       false,
		// Agent transcripts do not store request ids in JSONL, so discovery copies
		// latestChatGenerationUUID from the matching global composer header.
		LatestRequestID: discovered.LatestRequestID,
	}, true
}

// Stream lazily yields transcript-shaped messages for one discovered Cursor
// artifact.
func (p *Parser) Stream(
	path string,
	opts conversation.LoadOptions,
) iter.Seq2[transcript.Message, error] {
	return func(yield func(transcript.Message, error) bool) {
		discovered, err := p.resolveDiscovered(path)
		if err != nil {
			yield(emptyMessage(), err)
			return
		}

		switch discovered.Kind {
		case discoveredKindGrok:
			streamGrokSession(path, yield)
		case discoveredKindJSONL:
			streamTranscript(discovered, opts, yield)
		case discoveredKindComposer:
			streamComposer(discovered, opts, yield)
		case discoveredKindLegacy:
			for _, bubble := range discovered.LegacyTab.Bubbles {
				mapped, include := mapLegacyBubble(bubble, opts)
				if !include {
					continue
				}

				if !yield(mapped, nil) {
					return
				}
			}
		}
	}
}

func (p *Parser) discoverJSONL(
	ctx context.Context,
	prior map[string]conversation.Record,
	priorStamps map[string]conversation.FileStamp,
	discovered map[string]discoveredArtifact,
	seenConversationIDs map[string]bool,
	jsonlPathsByConversationID map[string][]string,
) ([]conversation.ScanCandidate, error) {
	roots, err := cursorjsonl.ResolveProjectRoots()
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.resolve_project_roots_failed",
			"concern",
			concern,
			"err",
			err,
		)

		return nil, fmt.Errorf("resolve cursor project roots: %w", err)
	}

	files, err := cursorjsonl.DiscoverTranscriptFiles(p.directories, roots)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.discover_transcripts_failed",
			"concern",
			concern,
			"err",
			err,
		)

		return nil, fmt.Errorf("discover cursor transcript files: %w", err)
	}

	resumeLinks, err := p.buildResumeLinkIndex(ctx, files, prior, priorStamps)
	if err != nil {
		return nil, err
	}

	unexpectedResumeLinks := 0

	candidates := make([]conversation.ScanCandidate, 0, len(files))
	for _, file := range files {
		info, err := os.Stat(file.Path)
		if err != nil {
			slog.WarnContext(
				ctx,
				"providers.cursor.parser.stat_jsonl_failed",
				"concern",
				concern,
				"path",
				file.Path,
				"err",
				err,
			)
			continue
		}

		candidates = append(
			candidates,
			conversation.ScanCandidate{
				MetadataChanged: false,
				Path:            file.Path,
				Selector:        "",
				Stamp: conversation.FileStamp{
					Size:  info.Size(),
					Mtime: info.ModTime(),
				},
			},
		)
		artifact, unexpectedResumeLink := p.buildJSONLDiscoveredArtifact(file, resumeLinks)
		if unexpectedResumeLink {
			unexpectedResumeLinks++
		}

		discovered[file.Path] = artifact
		seenConversationIDs[file.ConversationID] = true
		jsonlPathsByConversationID[file.ConversationID] = append(
			jsonlPathsByConversationID[file.ConversationID],
			file.Path,
		)
	}

	if unexpectedResumeLinks > 0 {
		// A resumed conversation that is not under a subagents/ directory means the
		// path rule no longer describes where Cursor puts these, which would
		// otherwise go unnoticed until subagent conversations quietly returned to
		// the index. These conversations keep user origin. This check is an early
		// warning, not a reclassification.
		slog.InfoContext(
			ctx,
			"providers.cursor.parser.resume_link_outside_subagents_dir",
			"concern",
			concern,
			"component",
			"cursor",
			"count",
			unexpectedResumeLinks,
		)
	}

	return candidates, nil
}

func (p *Parser) buildJSONLDiscoveredArtifact(
	file cursorjsonl.TranscriptFile,
	resumeLinks resumeLinkIndex,
) (discoveredArtifact, bool) {
	// The path shape decides whether a transcript is a subagent conversation:
	// its own place under a subagents/ directory, or a top-level twin sharing a
	// uuid with one in the same project. The resume link corroborates that call
	// and supplies the parent reference when it exists, because the provider
	// stated that link outright. A resume link that disagrees with the path is
	// logged and otherwise ignored: acting on it alone would hide a conversation
	// the layout says is the user's own, which is the loss this classification
	// exists to prevent.
	resumeParentID, resumedByAConversation := resumeLinks.parentOf(file.ConversationID)
	parentConversationID := firstNonEmptyString(
		file.ParentConversationID,
		file.TwinSubagentParentID,
	)
	origin := originFromParentConversationID(parentConversationID)
	unexpectedResumeLink := false
	switch {
	case origin == conversation.OriginSubagent && resumedByAConversation:
		parentConversationID = resumeParentID
	case resumedByAConversation:
		unexpectedResumeLink = true
	}

	var artifact discoveredArtifact
	artifact.Kind = discoveredKindJSONL
	artifact.Path = file.Path
	artifact.ConversationID = file.ConversationID
	artifact.ProjectKey = file.ProjectKey
	artifact.GrokProject = file.GrokProject
	artifact.Origin = origin
	artifact.ParentConversationID = parentConversationID
	p.mu.Lock()
	if cached, ok := p.resumeLinks[file.Path]; ok {
		artifact.TranscriptHeader = &cached.header
	}

	p.mu.Unlock()

	return artifact, unexpectedResumeLink
}

// originFromParentConversationID reads the origin off the path shape, which is
// the one classifier both the Discover pass and the direct resolve can apply.
// A transcript nested under another conversation's subagents/ directory has
// that conversation's id as its parent id. A conversation's own transcript has
// no parent id.
func originFromParentConversationID(parentConversationID string) conversation.Origin {
	if parentConversationID == "" {
		return conversation.OriginUser
	}

	return conversation.OriginSubagent
}

func discoverSQLite(
	ctx context.Context,
	priorStamps map[string]conversation.FileStamp,
	prior map[string]conversation.Record,
	discovered map[string]discoveredArtifact,
	seenConversationIDs map[string]bool,
	jsonlPathsByConversationID map[string][]string,
) ([]conversation.ScanCandidate, bool, error) {
	roots, err := cursorstore.ResolveDataRootsFromEnv(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.resolve_data_roots_failed",
			"concern",
			concern,
			"err",
			err,
		)

		return nil, false, fmt.Errorf("resolve cursor data roots: %w", err)
	}

	candidates := make([]conversation.ScanCandidate, 0)
	anyGlobalErr := false

	for _, root := range roots {
		inventory := cursorstore.ReadWorkspaceInventory(ctx, root)
		composerCandidates, rootGlobalErr := discoverComposersForRoot(
			ctx,
			root,
			inventory,
			priorStamps,
			prior,
			discovered,
			seenConversationIDs,
			jsonlPathsByConversationID,
		)
		if rootGlobalErr != nil {
			anyGlobalErr = true
		}

		candidates = append(candidates, composerCandidates...)
		candidates = append(candidates, discoverLegacyForRoot(root, inventory, discovered)...)
	}

	if anyGlobalErr {
		preservePriorJSONLRequestIDs(discovered, prior, jsonlPathsByConversationID)
	}

	return candidates, anyGlobalErr, nil
}

func discoverComposersForRoot(
	ctx context.Context,
	root cursorstore.DataRoot,
	inventory cursorstore.WorkspaceInventory,
	priorStamps map[string]conversation.FileStamp,
	prior map[string]conversation.Record,
	discovered map[string]discoveredArtifact,
	seenConversationIDs map[string]bool,
	jsonlPathsByConversationID map[string][]string,
) ([]conversation.ScanCandidate, error) {
	global := cursorstore.ReadGlobalDiscovery(ctx, root.GlobalDBPath)
	enrichJSONLRequestIDs(discovered, jsonlPathsByConversationID, global.Headers)

	composerIDs := sortedComposerHeaderIDs(global.Headers)
	backgroundIDs := backgroundComposerIDMap(global.Background)
	metadataIndex := cursorstore.MergeWorkspaceComposerMetadata(
		ctx,
		root,
		global.Metadata,
		inventory,
	)
	rootHash := RootHash(root.RootDir)

	candidates := make([]conversation.ScanCandidate, 0, len(composerIDs))
	preserved := 0
	omitted := 0

	for _, composerID := range composerIDs {
		if seenConversationIDs[composerID] {
			continue
		}

		header := global.Headers[composerID]
		path := BuildVirtualPath(rootHash, VirtualKindComposer, composerID)
		if path == "" {
			continue
		}

		stock, stored := global.Stocks[composerID]
		if !stored {
			stock.Conclusive = true
		}

		stamp, admitted := resolveComposerStamp(
			ctx,
			root.GlobalDBPath,
			composerID,
			header,
			priorStamps[path],
			stock,
			global.Err,
			&preserved,
			&omitted,
		)
		if !admitted {
			continue
		}

		info, hasInfo := metadataIndex.ByComposerID[composerID]
		if global.Err == nil && stock.Conclusive {
			stamp = stampCoveringMetadata(stamp, info, hasInfo)
		}

		if metadataIndex.Err != nil {
			if previous, known := priorStamps[path]; known {
				// A partial metadata read returns the prior record below. Keep its
				// stamp too, so recovery still triggers a scan of the current header.
				stamp = previous
			}
		}

		candidates = append(
			candidates,
			conversation.ScanCandidate{
				MetadataChanged: false,
				Path:            path,
				Selector:        "",
				Stamp:           stamp,
			},
		)
		priorRecord, hasPriorRecord := prior[path]
		discovered[path] = buildComposerDiscoveredArtifact(
			path,
			root.RootDir,
			composerID,
			header,
			info,
			hasInfo,
			metadataIndex.Err == nil && global.Err == nil,
			priorRecord,
			hasPriorRecord,
			backgroundIDs[composerID],
		)
	}

	if global.Err != nil {
		warnGlobalComposerDiscoveryFailure(ctx, root.GlobalDBPath, global.Err, preserved, omitted)
	}

	return candidates, global.Err
}

func sortedComposerHeaderIDs(headers map[string]cursorstore.ComposerHeader) []string {
	composerIDs := make([]string, 0, len(headers))
	for id := range headers {
		composerIDs = append(composerIDs, id)
	}

	slices.Sort(composerIDs)

	return composerIDs
}

func backgroundComposerIDMap(background []cursorstore.BackgroundComposer) map[string]bool {
	backgroundIDs := make(map[string]bool, len(background))
	for _, composer := range background {
		backgroundIDs[composer.ComposerID] = true
	}

	return backgroundIDs
}

func resolveComposerStamp(
	ctx context.Context,
	globalDBPath string,
	composerID string,
	header cursorstore.ComposerHeader,
	priorStamp conversation.FileStamp,
	stock cursorstore.ComposerBubbleStock,
	globalErr error,
	preserved *int,
	omitted *int,
) (conversation.FileStamp, bool) {
	if globalErr != nil {
		stamp, admitted := preserveComposerAfterGlobalFailure(priorStamp)
		if admitted {
			*preserved++
		} else {
			*omitted++
		}

		return stamp, admitted
	}

	return composerScanStamp(ctx, globalDBPath, composerID, header, priorStamp, stock, nil)
}

func buildComposerDiscoveredArtifact(
	path string,
	rootDir string,
	composerID string,
	header cursorstore.ComposerHeader,
	info cursorstore.ComposerMetadata,
	hasInfo bool,
	metadataComplete bool,
	priorRecord conversation.Record,
	hasPriorRecord bool,
	isBackground bool,
) discoveredArtifact {
	var artifact discoveredArtifact
	artifact.Kind = discoveredKindComposer
	artifact.Path = path
	artifact.MetadataComplete = metadataComplete
	artifact.PriorRecord = priorRecord
	artifact.HasPriorRecord = hasPriorRecord
	artifact.RootDir = rootDir
	artifact.ComposerID = composerID
	artifact.ComposerHeader = header
	artifact.ComposerInfo = info
	artifact.HasInfo = hasInfo
	artifact.IsBackground = isBackground

	return artifact
}

func enrichJSONLRequestIDs(
	discovered map[string]discoveredArtifact,
	jsonlPathsByConversationID map[string][]string,
	headers map[string]cursorstore.ComposerHeader,
) {
	for conversationID, paths := range jsonlPathsByConversationID {
		header, ok := headers[conversationID]
		if !ok || header.LatestChatGenerationUUID == "" {
			continue
		}

		for _, path := range paths {
			artifact, exists := discovered[path]
			if !exists || artifact.Kind != discoveredKindJSONL || artifact.LatestRequestID != "" {
				continue
			}

			artifact.LatestRequestID = header.LatestChatGenerationUUID
			discovered[path] = artifact
		}
	}
}

func preservePriorJSONLRequestIDs(
	discovered map[string]discoveredArtifact,
	prior map[string]conversation.Record,
	jsonlPathsByConversationID map[string][]string,
) {
	for _, paths := range jsonlPathsByConversationID {
		for _, path := range paths {
			artifact, exists := discovered[path]
			if !exists || artifact.Kind != discoveredKindJSONL || artifact.LatestRequestID != "" {
				continue
			}

			previous, ok := prior[path]
			if !ok || previous.LatestRequestID == "" {
				continue
			}

			artifact.LatestRequestID = previous.LatestRequestID
			discovered[path] = artifact
		}
	}
}

func discoverLegacyForRoot(
	root cursorstore.DataRoot,
	inventory cursorstore.WorkspaceInventory,
	discovered map[string]discoveredArtifact,
) []conversation.ScanCandidate {
	rootHash := RootHash(root.RootDir)
	candidates := make([]conversation.ScanCandidate, 0)

	for _, entry := range inventory.Entries {
		candidates = append(
			candidates,
			discoverLegacyForEntry(rootHash, entry.Entry, entry.Data, discovered)...,
		)
	}

	return candidates
}

func discoverLegacyForEntry(
	rootHash string,
	entry cursorstore.WorkspaceEntry,
	data cursorstore.WorkspaceDiscovery,
	discovered map[string]discoveredArtifact,
) []conversation.ScanCandidate {
	chatData, workspaceRoot := data.Legacy, data.WorkspaceRoot

	candidates := make([]conversation.ScanCandidate, 0, len(chatData.Tabs))
	for _, tab := range chatData.Tabs {
		if len(tab.Bubbles) == 0 {
			continue
		}

		id := legacyID(entry.WorkspaceHash, tab.TabID)
		path := BuildVirtualPath(rootHash, VirtualKindLegacy, id)
		if path == "" {
			continue
		}

		candidates = append(
			candidates,
			conversation.ScanCandidate{
				MetadataChanged: false,
				Path:            path,
				Selector:        "",
				Stamp:           legacyScanStamp(data),
			},
		)
		var artifact discoveredArtifact
		artifact.Kind = discoveredKindLegacy
		artifact.Path = path
		artifact.LegacyTab = tab
		artifact.WorkspaceRoot = workspaceRoot
		discovered[path] = artifact
	}

	return candidates
}

func streamComposer(
	discovered discoveredArtifact,
	opts conversation.LoadOptions,
	yield func(transcript.Message, error) bool,
) {
	ctx := context.Background()

	dbPath, err := globalDBPathForDiscovered(ctx, discovered)
	if err != nil {
		yield(emptyMessage(), err)
		return
	}

	db, err := cursorstore.OpenReadOnlyDatabase(ctx, dbPath)
	if err != nil {
		yield(emptyMessage(), fmt.Errorf("open cursor global db %s: %w", dbPath, err))
		return
	}

	defer func() { _ = db.Close() }()

	// Ordering needs every stored bubble's write time before it can place any of
	// them, because the header's reference list is not a complete index of the
	// chat and following it lazily would stream a conversation with real turns
	// missing. Only the ordering is eager: the store settles the order from a
	// digest of each row and then reads the bubbles themselves one at a time, so
	// declining a message here stops the read.
	// The id comes from the artifact rather than the header payload, because the
	// artifact's id is the one derived from the key the rows are stored under.
	err = cursorstore.StreamComposerBubbles(
		ctx,
		db,
		discovered.ComposerID,
		discovered.ComposerHeader,
		func(bubble cursorstore.Bubble) bool {
			mapped, include := mapComposerBubble(ctx, bubble, opts)
			if !include {
				return true
			}

			return yield(mapped, nil)
		},
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.stream_composer_failed",
			"concern",
			concern,
			"path",
			dbPath,
			"composer_id",
			discovered.ComposerID,
			"err",
			err,
		)
		yield(
			emptyMessage(),
			fmt.Errorf("load cursor composer %q bubbles: %w", discovered.ComposerID, err),
		)

		return
	}
}

// readWorkspaceRoot reads the folder a workspace is open on. A workspace stored
// without a descriptor is a window opened on no folder. It has no root rather
// than an unreadable one, and that state is not a failure worth a log line.
func readWorkspaceRoot(entry cursorstore.WorkspaceEntry) string {
	if entry.WorkspaceJSONPath == "" {
		return ""
	}

	workspaceRoot, _ := cursorstore.ReadWorkspaceFolderPath(entry.WorkspaceJSONPath)

	return workspaceRoot
}

func backgroundComposerIDSet(ctx context.Context, db *sql.DB, path string) map[string]bool {
	backgroundIDs := make(map[string]bool)
	backgroundComposers, err := cursorstore.ListBackgroundComposers(ctx, db)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.list_background_composers_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return backgroundIDs
	}

	for _, backgroundComposer := range backgroundComposers {
		backgroundIDs[backgroundComposer.ComposerID] = true
	}

	return backgroundIDs
}

func globalDBPathForDiscovered(
	ctx context.Context,
	discovered discoveredArtifact,
) (string, error) {
	roots, err := cursorstore.ResolveDataRootsFromEnv(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.resolve_data_roots_failed",
			"concern",
			concern,
			"path",
			discovered.Path,
			"err",
			err,
		)

		return "", fmt.Errorf("resolve cursor data roots: %w", err)
	}

	if discovered.RootDir != "" {
		for _, root := range roots {
			if root.RootDir == discovered.RootDir {
				return root.GlobalDBPath, nil
			}
		}
	}

	virtualPath, err := ParseVirtualPath(discovered.Path)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.virtual_path_parse_failed",
			"concern",
			concern,
			"path",
			discovered.Path,
			"err",
			err,
		)

		return "", fmt.Errorf("parse cursor virtual path: %w", err)
	}

	for _, root := range roots {
		if RootHash(root.RootDir) == virtualPath.RootHash {
			return root.GlobalDBPath, nil
		}
	}

	slog.WarnContext(
		ctx,
		"providers.cursor.parser.root_not_found",
		"concern",
		concern,
		"path",
		discovered.Path,
	)

	return "", fmt.Errorf("cursor root not found for %s", discovered.Path)
}

func composerArtifactKind(isBackground bool) string {
	if isBackground {
		return artifactKindCursorBackground
	}

	return artifactKindCursorComposer
}

func msToTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}

	return time.Unix(0, ms*int64(time.Millisecond))
}

// cursorSpawnLineage records the conversation that dispatched a subagent
// transcript. Cursor states its parent either through the containing directory or
// through a resume link. Unlike Claude, the relationship is recorded data rather
// than an inference, and it uses the same typed lineage that Codex and Zed use.
func cursorSpawnLineage(parentConversationID string) *conversation.Lineage {
	parentConversationID = strings.TrimSpace(parentConversationID)
	if parentConversationID == "" {
		return nil
	}

	return &conversation.Lineage{
		Kind:              conversation.ConversationLineageKindSpawn,
		ParentProvider:    providerid.ProviderCursor,
		ParentNativeID:    parentConversationID,
		ParentMessageUUID: "",
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			return trimmed
		}
	}

	return ""
}

func truncateTitle(title string) string {
	trimmed := strings.TrimSpace(title)
	runes := []rune(trimmed)
	if len(runes) <= maxTitleRunes {
		return trimmed
	}

	return string(runes[:maxTitleRunes])
}

func emptyRecord() conversation.Record {
	var record conversation.Record
	return record
}

func emptyDiscoveredArtifact() discoveredArtifact {
	var artifact discoveredArtifact
	return artifact
}
