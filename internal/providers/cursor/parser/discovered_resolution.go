package parser

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	cursorjsonl "goodkind.io/clyde/internal/providers/cursor/jsonl"
	cursorstore "goodkind.io/clyde/internal/providers/cursor/store"
)

var (
	errCursorArtifactNotFound  = errors.New("not found")
	errCursorPathNotDiscovered = errors.New("not discovered")
	errInvalidCursorLegacyID   = errors.New("invalid cursor legacy id")
)

func (p *Parser) resolveDiscovered(path string) (discoveredArtifact, error) {
	var emptyDiscovered discoveredArtifact
	if strings.HasPrefix(path, checkpointPrefix) {
		checkpoint := emptyDiscovered
		checkpoint.Kind = discoveredKindCheckpoint
		checkpoint.Path = path

		return checkpoint, nil
	}

	p.mu.Lock()
	discovered, ok := p.discovered[path]
	p.mu.Unlock()
	if ok {
		return discovered, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), resolveLookupTimeout)
	defer cancel()

	var resolved discoveredArtifact
	var err error
	if !strings.HasPrefix(path, virtualPathPrefix) {
		resolved, err = resolveJSONLDiscovered(ctx, path)
	} else {
		resolved, err = resolveVirtualDiscovered(ctx, path)
	}

	if err != nil {
		return emptyDiscovered, err
	}

	p.mu.Lock()
	p.discovered[path] = resolved
	p.mu.Unlock()

	return resolved, nil
}

func resolveJSONLDiscovered(ctx context.Context, path string) (discoveredArtifact, error) {
	if _, err := os.Stat(path); err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.stat_jsonl_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return emptyDiscoveredArtifact(), fmt.Errorf("stat cursor transcript %s: %w", path, err)
	}

	file, matched, err := cursorjsonl.MatchTranscriptFile(path)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.match_transcript_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return emptyDiscoveredArtifact(), fmt.Errorf("match cursor transcript file: %w", err)
	}

	if !matched {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.jsonl_path_not_found",
			"concern",
			concern,
			"path",
			path,
		)

		return emptyDiscoveredArtifact(), fmt.Errorf(
			"cursor transcript path %w: %s",
			errCursorPathNotDiscovered,
			path,
		)
	}

	// The direct resolve has no resume-link index, which Discover builds over
	// every parent transcript. The path shape is the classifier either way,
	// including the subagents/ twin of a top-level uuid, so this record carries
	// the same origin and parent Discover would have given it rather than an
	// unspecified origin that would bypass the setting.
	parentConversationID := firstNonEmptyString(
		file.ParentConversationID,
		file.TwinSubagentParentID,
	)
	var artifact discoveredArtifact
	artifact.Kind = discoveredKindJSONL
	artifact.Path = file.Path
	artifact.ConversationID = file.ConversationID
	artifact.ProjectKey = file.ProjectKey
	artifact.Origin = originFromParentConversationID(parentConversationID)
	artifact.ParentConversationID = parentConversationID

	return artifact, nil
}

func resolveVirtualDiscovered(ctx context.Context, path string) (discoveredArtifact, error) {
	virtualPath, err := ParseVirtualPath(path)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.virtual_path_parse_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return emptyDiscoveredArtifact(), fmt.Errorf("parse cursor virtual path: %w", err)
	}

	roots, err := cursorstore.ResolveDataRootsFromEnv(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.resolve_data_roots_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return emptyDiscoveredArtifact(), fmt.Errorf("resolve cursor data roots: %w", err)
	}

	for _, root := range roots {
		if RootHash(root.RootDir) != virtualPath.RootHash {
			continue
		}

		switch virtualPath.Kind {
		case VirtualKindComposer:
			return resolveComposerDiscovered(ctx, root, path, virtualPath.ID)
		case VirtualKindLegacy:
			return resolveLegacyDiscovered(ctx, root, path, virtualPath.ID)
		}
	}

	slog.WarnContext(
		ctx,
		"providers.cursor.parser.virtual_path_not_found",
		"concern",
		concern,
		"path",
		path,
		"kind",
		virtualPath.Kind,
		"id",
		virtualPath.ID,
	)

	return emptyDiscoveredArtifact(), fmt.Errorf(
		"cursor path %w: %s",
		errCursorPathNotDiscovered,
		path,
	)
}

func resolveComposerDiscovered(
	ctx context.Context,
	root cursorstore.DataRoot,
	path string,
	composerID string,
) (discoveredArtifact, error) {
	database, availability := openOptionalDatabase(ctx, root.GlobalDBPath, "global_db")
	if availability != databaseAvailabilityOpen {
		return emptyDiscoveredArtifact(), fmt.Errorf(
			"cursor global db %w: %s",
			errCursorArtifactNotFound,
			root.GlobalDBPath,
		)
	}

	defer func() { _ = database.Close() }()

	header, found, err := cursorstore.ReadComposerHeader(ctx, database, composerID)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.read_composer_header_failed",
			"concern",
			concern,
			"path",
			root.GlobalDBPath,
			"composer_id",
			composerID,
			"err",
			err,
		)

		return emptyDiscoveredArtifact(), fmt.Errorf(
			"read cursor composer header %q: %w",
			composerID,
			err,
		)
	}

	if !found {
		return emptyDiscoveredArtifact(), fmt.Errorf(
			"cursor composer %q %w",
			composerID,
			errCursorArtifactNotFound,
		)
	}

	metadataIndex := composerMetadataIndex(ctx, database, root)
	info, hasInfo := metadataIndex.ByComposerID[composerID]
	backgroundIDs := backgroundComposerIDSet(ctx, database, root.GlobalDBPath)
	var artifact discoveredArtifact
	artifact.Kind = discoveredKindComposer
	artifact.Path = path
	// This path resolves one chat on demand, outside any scan, so there is no
	// prior record to fall back to and the metadata read stands on its own.
	artifact.MetadataComplete = true
	artifact.RootDir = root.RootDir
	artifact.ComposerID = composerID
	artifact.ComposerHeader = header
	artifact.ComposerInfo = info
	artifact.HasInfo = hasInfo
	artifact.IsBackground = backgroundIDs[composerID]

	return artifact, nil
}

func resolveLegacyDiscovered(
	ctx context.Context,
	root cursorstore.DataRoot,
	path string,
	id string,
) (discoveredArtifact, error) {
	workspaceHash, tabID, ok := splitLegacyID(id)
	if !ok {
		return emptyDiscoveredArtifact(), fmt.Errorf("%w %q", errInvalidCursorLegacyID, id)
	}

	listing, err := root.ListWorkspaceEntries()
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.list_workspace_entries_failed",
			"concern",
			concern,
			"path",
			root.WorkspaceStorageDir,
			"err",
			err,
		)

		return emptyDiscoveredArtifact(), fmt.Errorf("list cursor workspace entries: %w", err)
	}

	for _, entry := range listing.Entries {
		if entry.WorkspaceHash != workspaceHash {
			continue
		}

		return resolveLegacyDiscoveredForEntry(ctx, path, tabID, entry)
	}

	if listing.Unreadable > 0 {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.workspace_entries_partially_read",
			"concern",
			concern,
			"path",
			root.WorkspaceStorageDir,
			"workspace_hash",
			workspaceHash,
			"unreadable",
			listing.Unreadable,
		)

		return emptyDiscoveredArtifact(), fmt.Errorf(
			"cursor workspace %q %w among the %d workspaces that could be read, and %d could not",
			workspaceHash,
			errCursorArtifactNotFound,
			len(listing.Entries),
			listing.Unreadable,
		)
	}

	return emptyDiscoveredArtifact(), fmt.Errorf(
		"cursor workspace %q %w",
		workspaceHash,
		errCursorArtifactNotFound,
	)
}

func resolveLegacyDiscoveredForEntry(
	ctx context.Context,
	path string,
	tabID string,
	entry cursorstore.WorkspaceEntry,
) (discoveredArtifact, error) {
	database, availability := openOptionalDatabase(ctx, entry.StateDBPath, "workspace_db")
	if availability != databaseAvailabilityOpen {
		return emptyDiscoveredArtifact(), fmt.Errorf(
			"cursor workspace db %w: %s",
			errCursorArtifactNotFound,
			entry.StateDBPath,
		)
	}

	defer func() { _ = database.Close() }()

	chatData, found, err := cursorstore.ReadLegacyChatData(ctx, database)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.read_legacy_chat_failed",
			"concern",
			concern,
			"path",
			entry.StateDBPath,
			"workspace_hash",
			entry.WorkspaceHash,
			"err",
			err,
		)

		return emptyDiscoveredArtifact(), fmt.Errorf("read cursor legacy chat: %w", err)
	}

	if !found {
		return emptyDiscoveredArtifact(), fmt.Errorf(
			"cursor legacy chat data %w",
			errCursorArtifactNotFound,
		)
	}

	for _, tab := range chatData.Tabs {
		if tab.TabID != tabID || len(tab.Bubbles) == 0 {
			continue
		}

		var artifact discoveredArtifact
		artifact.Kind = discoveredKindLegacy
		artifact.Path = path
		artifact.LegacyTab = tab
		artifact.WorkspaceRoot = readWorkspaceRoot(entry)

		return artifact, nil
	}

	return emptyDiscoveredArtifact(), fmt.Errorf(
		"cursor legacy tab %q %w",
		tabID,
		errCursorArtifactNotFound,
	)
}
