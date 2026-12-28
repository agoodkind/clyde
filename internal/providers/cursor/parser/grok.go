package parser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/providerid"
	cursorjsonl "goodkind.io/clyde/internal/providers/cursor/jsonl"
	cursorstore "goodkind.io/clyde/internal/providers/cursor/store"
	"goodkind.io/clyde/internal/transcript"
)

const (
	discoveredKindGrok      = "grok_session"
	artifactKindGrok        = "grok_build_session"
	grokSessionDatabase     = "session.sqlite"
	grokSessionMetadataFile = "meta.json"
)

var errGrokSessionIDMismatch = errors.New("session metadata ID does not match the directory")

type grokSessionMetadata struct {
	SessionID      string   `json:"sessionId"`
	Title          string   `json:"title"`
	WorkspacePaths []string `json:"workspacePaths"`
	CreatedAtMs    int64    `json:"createdAtMs"`
	UpdatedAtMs    int64    `json:"updatedAtMs"`
	Archived       bool     `json:"isArchived"`
}

func grokSessionsEnabled() bool {
	return strings.TrimSpace(os.Getenv("CLYDE_CURSOR_DATA_DIRS")) == ""
}

func grokSessionDirectory() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		slog.Warn("providers.cursor.parser.grok_home_failed", "concern", concern, "err", err)

		return "", fmt.Errorf("resolve Grok Build session home: %w", err)
	}

	return filepath.Join(home, ".grok", "agent-host-daemon", "sessions"), nil
}

func (p *Parser) discoverGrokSessions(
	ctx context.Context,
) ([]conversation.ScanCandidate, map[string]discoveredArtifact, error) {
	if !grokSessionsEnabled() {
		p.storeGrokMetadata(nil)

		return nil, nil, nil
	}

	root, err := grokSessionDirectory()
	if err != nil {
		return nil, nil, err
	}

	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		p.storeGrokMetadata(nil)

		return nil, nil, nil
	}

	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.parser.grok_discover_failed",
			"concern",
			concern,
			"path",
			root,
			"err",
			err,
		)

		return nil, nil, fmt.Errorf("list Grok Build sessions: %w", err)
	}

	candidates := make([]conversation.ScanCandidate, 0, len(entries))

	artifacts := make(map[string]discoveredArtifact, len(entries))
	metadataFiles := make(map[string]grokMetadataFile, len(entries))

	p.mu.Lock()
	priorMetadataFiles := p.grokMetadataFiles
	p.mu.Unlock()

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("discover Grok Build sessions: %w", err)
		}

		if !entry.IsDir() {
			continue
		}

		path := filepath.Join(root, entry.Name(), grokSessionDatabase)

		metadataFile, artifact, stamp, err := readGrokSession(
			path,
			priorMetadataFiles[path],
			p.readGrokMetadata,
		)
		if metadataFile.reusable {
			metadataFiles[path] = metadataFile
		}

		if err != nil {
			slog.DebugContext(
				ctx,
				"providers.cursor.parser.grok_session_unavailable",
				"concern",
				concern,
				"path",
				path,
				"err",
				err,
			)

			continue
		}

		artifacts[path] = artifact
		candidates = append(
			candidates,
			conversation.ScanCandidate{
				Path:            path,
				Selector:        "",
				Stamp:           stamp,
				MetadataChanged: false,
			},
		)
	}

	p.storeGrokMetadata(metadataFiles)

	return candidates, artifacts, nil
}

func (p *Parser) storeGrokMetadata(metadataFiles map[string]grokMetadataFile) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.grokMetadataFiles = metadataFiles
}

// grokMetadataFile is the decoded content of one metadata file and the file
// state it was read at. Callers must not change the metadata.
type grokMetadataFile struct {
	stamp    conversation.FileStamp
	length   int64
	metadata grokSessionMetadata
	reusable bool
}

// readGrokSession returns one session and the metadata file that it used. It
// reuses prior while the metadata file is unchanged. A failed read is never
// reusable. The next Discover then reads the file and reports it again.
func readGrokSession(
	path string,
	prior grokMetadataFile,
	readFile func(string) ([]byte, error),
) (grokMetadataFile, discoveredArtifact, conversation.FileStamp, error) {
	var metadataFile grokMetadataFile
	var artifact discoveredArtifact
	var stamp conversation.FileStamp

	metadataPath := filepath.Join(filepath.Dir(path), grokSessionMetadataFile)

	// Read the stamp before the content. A write during the read then gives
	// the next Discover a different stamp.
	metadataInfo, statErr := os.Stat(metadataPath)
	if statErr == nil {
		metadataFile.stamp = conversation.FileStamp{
			Size:  metadataInfo.Size(),
			Mtime: metadataInfo.ModTime(),
		}
	}

	if statErr == nil && prior.reusable && prior.stamp.Equal(metadataFile.stamp) {
		metadataFile = prior
	} else {
		metadataBytes, err := readFile(metadataPath)
		if err != nil {
			return metadataFile, artifact, stamp, fmt.Errorf("read Grok Build metadata: %w", err)
		}

		if err := json.Unmarshal(metadataBytes, &metadataFile.metadata); err != nil {
			slog.Warn(
				"providers.cursor.parser.grok_metadata_decode_failed",
				"concern",
				concern,
				"path",
				metadataPath,
				"err",
				err,
			)

			return metadataFile, artifact, stamp, fmt.Errorf("decode Grok Build metadata: %w", err)
		}

		metadataFile.length = int64(len(metadataBytes))
		metadataFile.reusable = statErr == nil
	}

	metadata := metadataFile.metadata
	if metadata.SessionID != filepath.Base(filepath.Dir(path)) {
		return metadataFile, artifact, stamp, errGrokSessionIDMismatch
	}

	info, err := os.Stat(path)
	if err != nil {
		return metadataFile, artifact, stamp, fmt.Errorf("stat Grok Build database: %w", err)
	}

	stamp.Size = info.Size() + metadataFile.length
	stamp.Mtime = laterGrokTime(info.ModTime(), metadataFile.stamp.Mtime)

	if wal, err := os.Stat(path + "-wal"); err == nil {
		stamp.Size += wal.Size()
		stamp.Mtime = laterGrokTime(stamp.Mtime, wal.ModTime())
	}

	artifact.Kind = discoveredKindGrok
	artifact.Path = path
	artifact.ConversationID = metadata.SessionID
	artifact.GrokSession = metadata

	return metadataFile, artifact, stamp, nil
}

func laterGrokTime(left time.Time, right time.Time) time.Time {
	if right.After(left) {
		return right
	}

	return left
}

func grokBuildRecord(
	artifact discoveredArtifact,
	stamp conversation.FileStamp,
) conversation.Record {
	metadata := artifact.GrokSession
	workspace := ""
	if len(metadata.WorkspacePaths) > 0 {
		workspace = metadata.WorkspacePaths[0]
	}

	return conversation.Record{
		ID: conversation.DerivedID(
			providerid.ProviderCursor,
			metadata.SessionID,
			artifact.Path,
		),
		Provider:        providerid.ProviderCursor,
		NativeID:        metadata.SessionID,
		Selector:        "",
		Lineage:         cursorSpawnLineage(artifact.ParentConversationID),
		Origin:          artifact.Origin,
		Title:           metadata.Title,
		TitleUncertain:  false,
		WorkspaceRoot:   workspace,
		ArtifactPath:    artifact.Path,
		ArtifactKind:    artifactKindGrok,
		Model:           "",
		CreatedAt:       msToTime(metadata.CreatedAtMs),
		UpdatedAt:       msToTime(metadata.UpdatedAtMs),
		SizeBytes:       stamp.Size,
		Archived:        metadata.Archived,
		LatestRequestID: "",
	}
}

func resolveGrokSession(path string) (discoveredArtifact, bool, error) {
	var empty discoveredArtifact
	if filepath.Base(path) != grokSessionDatabase || !grokSessionsEnabled() {
		return empty, false, nil
	}

	root, err := grokSessionDirectory()
	if err != nil {
		return empty, false, err
	}

	if filepath.Dir(filepath.Dir(path)) != root {
		return empty, false, nil
	}

	var unread grokMetadataFile
	_, artifact, _, err := readGrokSession(path, unread, os.ReadFile)

	return artifact, true, err
}

func streamGrokSession(
	path string,
	yield func(transcript.Message, error) bool,
) {
	for source, err := range cursorstore.StreamGrokPromptMessages(context.Background(), path) {
		if err != nil {
			yield(emptyMessage(), err)

			return
		}

		if source.Role != cursorjsonl.RoleUser && source.Role != cursorjsonl.RoleAssistant {
			continue
		}

		if source.Text == "" && len(source.Calls) == 0 {
			continue
		}

		tools := make([]transcript.ToolCall, 0, len(source.Calls))
		for _, call := range source.Calls {
			input := transcript.ToolInputJSON{Raw: cloneRaw(call.Args)}
			display, language := toolDisplayText(call.Name, input)
			tools = append(
				tools,
				transcript.ToolCall{
					ID:               call.ID,
					Name:             call.Name,
					Input:            input,
					Display:          display,
					DisplayLang:      language,
					Output:           "",
					IsError:          false,
					Attachments:      nil,
					Timestamp:        nil,
					TimestampUnknown: true,
				},
			)
		}

		message := emptyMessage()
		message.UUID = fmt.Sprintf("%s:%d", source.BlobRef, source.Index)
		message.Role = source.Role
		message.Visibility = transcript.MessageVisibilityVisible
		message.Text = source.Text
		message.HasTools = len(tools) > 0
		message.Tools = tools

		if !yield(message, nil) {
			return
		}
	}
}

// keepLatestGrokSessions selects one record for IDs shared with Grok Build.
// Existing Cursor twins without a Grok Build copy keep their own origin rules.
func keepLatestGrokSessions(
	candidates []conversation.ScanCandidate,
	grokCandidates []conversation.ScanCandidate,
	discovered map[string]discoveredArtifact,
	prior map[string]conversation.Record,
) []conversation.ScanCandidate {
	candidates = append(candidates, grokCandidates...)
	grokIDs := make(map[string]bool, len(grokCandidates))

	for _, artifact := range discovered {
		if artifact.Kind == discoveredKindGrok || artifact.GrokProject {
			grokIDs[artifact.ConversationID] = true
		}
	}

	if len(grokIDs) == 0 {
		return candidates
	}

	preferred := make(map[string]grokSource, len(grokIDs))
	lineage := make(map[string]string)
	dropped := make(map[string]bool)

	for _, candidate := range candidates {
		artifact := discovered[candidate.Path]
		source := grokSourceForCandidate(candidate, artifact, prior[candidate.Path])
		if !grokIDs[source.id] {
			continue
		}

		if artifact.ParentConversationID != "" {
			lineage[source.id] = artifact.ParentConversationID
		}

		current, found := preferred[source.id]
		if found && !source.updated.After(current.updated) {
			dropped[source.path] = true

			continue
		}

		if found {
			dropped[current.path] = true
		}

		preferred[source.id] = source
	}

	for conversationID, source := range preferred {
		artifact := discovered[source.path]
		if artifact.Kind != discoveredKindGrok || lineage[conversationID] == "" {
			continue
		}

		artifact.Origin = conversation.OriginSubagent
		artifact.ParentConversationID = lineage[conversationID]
		discovered[source.path] = artifact
	}

	result := make([]conversation.ScanCandidate, 0, len(candidates)-len(dropped))
	for _, candidate := range candidates {
		if !dropped[candidate.Path] {
			result = append(result, candidate)
		}
	}

	return result
}

type grokSource struct {
	id      string
	path    string
	updated time.Time
}

func grokSourceForCandidate(
	candidate conversation.ScanCandidate,
	artifact discoveredArtifact,
	prior conversation.Record,
) grokSource {
	source := grokSource{id: prior.NativeID, path: candidate.Path, updated: prior.UpdatedAt}
	switch artifact.Kind {
	case discoveredKindGrok:
		source.id = artifact.ConversationID
		source.updated = msToTime(artifact.GrokSession.UpdatedAtMs)
	case discoveredKindJSONL:
		source.id = artifact.ConversationID
		source.updated = candidate.Stamp.Mtime
	case discoveredKindComposer:
		source.id = artifact.ComposerID
		source.updated = composerUpdatedAt(artifact.ComposerHeader)
	}

	return source
}

func grokSessionRequiresFullDiscovery(
	prior map[string]conversation.Record,
	artifacts map[string]discoveredArtifact,
) bool {
	for path, record := range prior {
		if record.ArtifactKind != artifactKindGrok {
			continue
		}

		artifact, exists := artifacts[path]
		if !exists || msToTime(artifact.GrokSession.UpdatedAtMs).Before(record.UpdatedAt) ||
			artifact.ConversationID != record.NativeID {
			return true
		}
	}

	return false
}
