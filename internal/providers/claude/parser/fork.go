package parser

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

type forkRecord struct {
	SessionID string           `json:"sessionId"`
	Sessions  []derivedSession `json:"sessions"`
}

type derivedSession struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Via  string `json:"via"`
}

// observeFork records a parent only when every fork record agrees.
func (index *provenanceIndex) observeFork(line []byte) {
	var record forkRecord
	if json.Unmarshal(line, &record) != nil {
		return
	}

	for _, session := range record.Sessions {
		if session.Type != "claude_code_session" || session.Via != "fork" {
			continue
		}

		if index.forkParents == nil {
			index.forkParents = make(map[string]string)
		}

		parent, seen := index.forkParents[record.SessionID]
		if seen && parent != session.ID {
			index.forkParents[record.SessionID] = ""

			continue
		}

		index.forkParents[record.SessionID] = session.ID
	}
}

// forkSources opens ancestors on demand during a filtered export.
type forkSources struct {
	directory string
	seen      map[string]bool
	files     []*os.File
}

func (sources *forkSources) close() {
	for _, file := range sources.files {
		_ = file.Close()
	}
}

func (sources *forkSources) attach(resolver *legacyResolver, sessionID string) {
	sources.seen[sessionID] = true
	parent := resolver.reader.index.forkParents[sessionID]
	if !filepath.IsLocal(parent) || filepath.Base(parent) != parent || sources.seen[parent] {
		return
	}

	resolver.loadParent = sync.OnceValue(func() *legacyResolver {
		ancestor, err := sources.open(parent)
		if err != nil {
			slog.Warn(
				"providers.claude.parser.fork_provenance_unavailable",
				"component",
				"claude",
				"concern",
				concern,
				"session_id",
				parent,
				"err",
				err,
			)
		}

		return ancestor
	})
}

func (sources *forkSources) open(parent string) (*legacyResolver, error) {
	file, err := os.OpenInRoot(sources.directory, parent+".jsonl")
	if err != nil {
		return nil, newResolutionError("fork parent "+parent, "open failed", err)
	}

	sources.files = append(sources.files, file)
	index := newProvenanceIndex()
	reader := bufio.NewReader(file)
	var offset int64

	for {
		line, readErr := reader.ReadBytes('\n')
		index.observe(trimLine(line), offset)
		offset += int64(len(line))
		if errors.Is(readErr, io.EOF) {
			break
		}

		if readErr != nil {
			return nil, newResolutionError("fork parent "+parent, "read failed", readErr)
		}
	}

	ancestor := newLegacyResolver(newProvenanceReader(file, index))
	sources.attach(ancestor, parent)

	return ancestor, nil
}

// parentSummaryResolver verifies the UUID and content of the inherited summary.
func (resolver *legacyResolver) parentSummaryResolver(
	uuid string,
	content string,
) (*legacyResolver, bool) {
	if resolver.loadParent == nil {
		return nil, false
	}

	parent := resolver.loadParent()
	if parent == nil {
		return nil, false
	}

	inherited, err := parent.summaryContent(uuid)
	if err != nil || inherited != content {
		return nil, false
	}

	return parent, true
}
