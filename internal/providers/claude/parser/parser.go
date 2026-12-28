// Package parser reads raw Claude Code transcript JSONL artifacts and implements
// the [conversation.Parser] interface. It owns all Claude-specific parsing:
// header discovery, streaming message parse, and tool-output attachment.
package parser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/dirwalk"
	"goodkind.io/clyde/internal/providerid"
	"goodkind.io/clyde/internal/transcript"
)

const (
	concern                = "providers.claude.parser"
	artifactKindTranscript = "transcript"
	// headerLineCap bounds how many lines ScanRecord reads before giving up on a
	// late custom title. The session header and first user message sit in the
	// first lines, so the early stop almost always fires well before this cap.
	headerLineCap = 256
	// scanBufferMax bounds a single transcript line during scanning.
	scanBufferMax = 4 * 1024 * 1024
	// lineReadBytes is the size of one read during a transcript read.
	lineReadBytes = 64 * 1024
	// untitledSubagentTranscriptTitle names a sidechain transcript that carries no
	// title of its own. It has no session id to fall back on either, because the
	// one it records belongs to the conversation that dispatched it.
	untitledSubagentTranscriptTitle = "Untitled Subagent Transcript"
)

// Parser implements [conversation.Parser] for Claude transcripts.
type Parser struct {
	// directories reuses the listings of unchanged transcript directories.
	directories *dirwalk.Cache
}

var _ conversation.Parser = (*Parser)(nil)

// New returns a Claude transcript parser.
func New() Parser {
	return Parser{directories: dirwalk.New(isTranscriptFilename)}
}

func isTranscriptFilename(name string) bool {
	return strings.HasSuffix(name, ".jsonl")
}

// Provider reports that this parser handles Claude artifacts.
func (Parser) Provider() providerid.Provider {
	return providerid.ProviderClaude
}

// emptyRecord returns the fully zeroed record used when an artifact yields no
// usable identity, written out so exhaustruct sees every field set.
func emptyRecord() conversation.Record {
	return conversation.Record{
		ID:              "",
		Provider:        providerid.ProviderUnspecified,
		NativeID:        "",
		Selector:        "",
		Lineage:         nil,
		Origin:          conversation.OriginUnspecified,
		Title:           "",
		TitleUncertain:  false,
		WorkspaceRoot:   "",
		ArtifactPath:    "",
		ArtifactKind:    "",
		Model:           "",
		CreatedAt:       time.Time{},
		UpdatedAt:       time.Time{},
		SizeBytes:       0,
		Archived:        false,
		LatestRequestID: "",
	}
}

// claudeHeader is the narrow projection [scanHeader] needs. It stays separate
// from [TranscriptEntry] so a header scan decodes only the record-shaping
// fields, and so a malformed timestamp costs the created time rather than the
// whole line.
type claudeHeader struct {
	SessionID string    `json:"sessionId"`
	CWD       string    `json:"cwd"`
	Timestamp string    `json:"timestamp"`
	Type      EntryType `json:"type"`
	Content   string    `json:"content"`
	// IsSidechain marks a transcript Claude Code wrote for a dispatched agent
	// rather than for the user's own session. Claude Code writes it on every
	// conversation record in the file, so any header line settles the origin. The
	// separate agent-<id>.jsonl filename is a naming convention rather than a
	// documented contract, so it is not consulted.
	IsSidechain bool            `json:"isSidechain"`
	CustomTitle string          `json:"customTitle"`
	ForkedFrom  *ForkedFrom     `json:"forkedFrom"`
	Message     json.RawMessage `json:"message"`
}

// Discover walks ~/.claude/projects and returns every transcript file as a scan
// candidate. The scan driver consults the stamps to skip unchanged files.
func (p Parser) Discover(
	ctx context.Context,
	prior map[string]conversation.Record,
) ([]conversation.ScanCandidate, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.claude.parser.home_failed",
			"concern",
			concern,
			"component",
			"claude",
			"err",
			err,
		)

		return nil, fmt.Errorf("resolve home dir: %w", err)
	}

	root := filepath.Join(home, ".claude", "projects")
	var out []conversation.ScanCandidate
	pass := p.directories.Begin()
	err = pass.WalkDir(
		root,
		func(path string, entry os.DirEntry, walkErr error) error {
			if ctx.Err() != nil {
				slog.WarnContext(
					ctx,
					"providers.claude.parser.canceled",
					"concern",
					concern,
					"component",
					"claude",
					"err",
					ctx.Err(),
				)

				return fmt.Errorf("discover Claude conversations canceled: %w", ctx.Err())
			}

			if walkErr != nil {
				if errors.Is(walkErr, os.ErrPermission) || errors.Is(walkErr, os.ErrNotExist) {
					return nil
				}

				slog.WarnContext(
					ctx,
					"providers.claude.parser.walk_entry_failed",
					"concern",
					concern,
					"component",
					"claude",
					"path",
					path,
					"err",
					walkErr,
				)

				return fmt.Errorf("walk Claude transcript entry: %w", walkErr)
			}

			if entry.IsDir() || !isTranscriptFilename(entry.Name()) {
				return nil
			}

			candidate, found := transcriptCandidate(ctx, path, entry, prior)
			if found {
				out = append(out, candidate)
			}

			return nil
		},
	)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}

		slog.WarnContext(
			ctx,
			"providers.claude.parser.walk_failed",
			"concern",
			concern,
			"component",
			"claude",
			"root",
			root,
			"err",
			err,
		)

		return nil, fmt.Errorf("walk Claude transcript root: %w", err)
	}

	pass.Commit()

	return out, nil
}

// transcriptCandidate reads the current file state of one transcript. The
// result is false when that state is unavailable.
func transcriptCandidate(
	ctx context.Context,
	path string,
	entry os.DirEntry,
	prior map[string]conversation.Record,
) (conversation.ScanCandidate, bool) {
	var unavailable conversation.ScanCandidate

	// A transcript under subagents/ is admitted rather than dropped here.
	// scanHeader reads its isSidechain marker, classifies it as subagent
	// origin, and gives it an artifact-hash identity so it cannot collide with
	// the parent conversation whose session id it records. The one conversation
	// setting then decides whether it is served. Dropping it here instead would
	// be a second, always-on skip the setting could not reach.
	info, infoErr := entry.Info()
	if infoErr != nil {
		if errors.Is(infoErr, os.ErrNotExist) {
			return unavailable, false
		}

		slog.WarnContext(
			ctx,
			"providers.claude.parser.stat_failed",
			"concern",
			concern,
			"component",
			"claude",
			"path",
			path,
			"err",
			infoErr,
		)

		return unavailable, false
	}

	return conversation.ScanCandidate{
		MetadataChanged: needsModelRescan(prior, path) && firstModelRescan(path),
		Path:            path,
		Selector:        "",
		Stamp: conversation.FileStamp{
			Size:  info.Size(),
			Mtime: info.ModTime(),
		},
	}, true
}

func needsModelRescan(prior map[string]conversation.Record, path string) bool {
	record, found := prior[path]
	if !found {
		return false
	}

	return record.Model == ""
}

// modelRescans lists the transcripts that this process already scanned again
// for a missing model. A changed transcript gets a new scan without this list.
var modelRescans sync.Map

func firstModelRescan(path string) bool {
	_, repeated := modelRescans.LoadOrStore(path, true)

	return !repeated
}

// ScanRecord reads only the top of a transcript and stops the moment it has the
// session id, a title, and a created time. It never reads to EOF and is bounded
// by headerLineCap so a late custom title cannot force a full read.
func (Parser) ScanRecord(path string, stamp conversation.FileStamp) (conversation.Record, bool) {
	file, err := openTranscriptFile(path)
	if err != nil {
		return emptyRecord(), false
	}

	defer func() { _ = file.Close() }()

	record, ok := scanHeader(file, path, stamp)
	if !ok {
		return record, false
	}

	if latest := tailModel(file, stamp.Size); latest != "" {
		record.Model = latest
	}

	return record, true
}

// headerFields stores the record fields that scanHeader reads from a transcript
// header. providerID is required; the rest are best-effort.
type headerFields struct {
	providerID            string
	title                 string
	workspaceRoot         string
	model                 string
	createdAt             time.Time
	isSidechain           bool
	forkedFromSessionID   string
	forkedFromMessageUUID string
}

func (fields headerFields) complete() bool {
	return fields.providerID != "" && fields.title != "" && !fields.createdAt.IsZero() &&
		fields.model != ""
}

// transcriptLines reads transcript lines and reuses one buffer for long
// lines.
type transcriptLines struct {
	reader *bufio.Reader
	path   string
	// limit is the largest line that next returns. Zero permits every line.
	limit int
	long  []byte
	// err is the read error after the last line, or nil.
	err error
}

func newTranscriptLines(r io.Reader, path string, readBytes int, limit int) transcriptLines {
	return transcriptLines{
		reader: bufio.NewReaderSize(r, readBytes),
		path:   path,
		limit:  limit,
		long:   nil,
		err:    nil,
	}
}

// next returns the next line with its line end and sets err. The line is
// valid until the following call. next returns an empty line in place of a
// line above limit.
func (lines *transcriptLines) next() []byte {
	line, err := lines.reader.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		lines.long = lines.long[:0]
		skipped := false

		for errors.Is(err, bufio.ErrBufferFull) {
			skipped = skipped || (lines.limit > 0 && len(lines.long)+len(line) > lines.limit)
			if !skipped {
				lines.long = append(lines.long, line...)
			}

			line, err = lines.reader.ReadSlice('\n')
		}

		lines.long = append(lines.long, line...)

		line = lines.long
		if skipped {
			line = nil
		}
	}

	lines.err = err

	return line
}

// readTrimmed returns the next line without surrounding space. It logs and
// wraps a read error other than [io.EOF].
func (lines *transcriptLines) readTrimmed() ([]byte, error) {
	line := bytes.TrimSpace(lines.next())
	if lines.err == nil {
		return line, nil
	}

	if errors.Is(lines.err, io.EOF) {
		return line, io.EOF
	}

	slog.Warn(
		"providers.claude.parser.scan_failed",
		"concern",
		concern,
		"component",
		"claude",
		"path",
		lines.path,
		"err",
		lines.err,
	)

	return line, fmt.Errorf("read transcript line in %s: %w", lines.path, lines.err)
}

// scanHeader reads transcript lines from r and stops the moment it has the
// session id, a title, a created time, and a model, or after headerLineCap
// lines. It is the reader-based core of [Parser.ScanRecord] so a test can wrap
// r to assert the read stays bounded and never hits EOF.
func scanHeader(
	r io.Reader,
	path string,
	stamp conversation.FileStamp,
) (conversation.Record, bool) {
	var fields headerFields
	lines := newTranscriptLines(r, path, lineReadBytes, scanBufferMax)
	// The scan keeps the fields that it collected before a read error.
	var scanErr error

	for range headerLineCap {
		if scanErr != nil {
			break
		}

		var line []byte

		line, scanErr = lines.readTrimmed()
		if len(line) == 0 {
			continue
		}

		var header claudeHeader
		if err := json.Unmarshal(line, &header); err != nil {
			continue
		}

		applyHeaderLine(&fields, header)
		if fields.complete() {
			break
		}
	}

	if fields.providerID == "" {
		return emptyRecord(), false
	}

	var lineage *conversation.Lineage
	if fields.forkedFromSessionID != "" {
		lineage = &conversation.Lineage{
			Kind:              conversation.ConversationLineageKindFork,
			ParentProvider:    providerid.ProviderClaude,
			ParentNativeID:    fields.forkedFromSessionID,
			ParentMessageUUID: fields.forkedFromMessageUUID,
		}
	}

	// A sidechain transcript records the session id of the conversation that
	// dispatched the agent, not one of its own, and that id is also the id of a
	// real user conversation. Deriving claude:<session-id> from it would make the
	// subagent record collide with the parent's, so a sidechain record takes an
	// artifact-hash id and claims no native session id at all. Discover admits
	// these files so the one conversation setting decides whether they are served,
	// which makes this the only barrier keeping the two identities apart.
	//
	// The agentId field on those records names the agent, which is a different
	// thing, and no parent lineage is invented from the borrowed session id.
	origin := conversation.OriginUser
	recordProviderID := fields.providerID
	if fields.isSidechain {
		origin = conversation.OriginSubagent
		recordProviderID = ""
	}

	// A transcript with no title of its own falls back to its session id, which is
	// what a person types to reach it. A sidechain transcript has no session id of
	// its own, and Resolve matches on title as well as id, so falling back to the
	// borrowed one would let a lookup for the parent conversation answer with the
	// agent's transcript.
	title := fields.title
	if title == "" {
		title = recordProviderID
	}

	if title == "" {
		title = untitledSubagentTranscriptTitle
	}

	return conversation.Record{
		ID:             conversation.DerivedID(providerid.ProviderClaude, recordProviderID, path),
		Provider:       providerid.ProviderClaude,
		NativeID:       recordProviderID,
		Selector:       "",
		Lineage:        lineage,
		Origin:         origin,
		Title:          title,
		TitleUncertain: false,
		WorkspaceRoot:  fields.workspaceRoot,
		ArtifactPath:   path,
		ArtifactKind:   artifactKindTranscript,
		Model:          fields.model,
		CreatedAt:      fields.createdAt,
		UpdatedAt:      stamp.Mtime,
		SizeBytes:      stamp.Size,
		Archived:       false,
		// Claude transcript headers carry no request id.
		LatestRequestID: "",
	}, true
}

// applyHeaderLine folds one decoded header line into the accumulating fields,
// keeping the first session id, cwd, and created time and preferring a custom
// title over the first user message.
func applyHeaderLine(fields *headerFields, header claudeHeader) {
	if header.SessionID != "" && fields.providerID == "" {
		fields.providerID = header.SessionID
		// The marker is read off the same record that supplied the session id, so
		// the origin describes whose conversation that id names. Latching it across
		// the whole header window instead would let one sidechain entry inside a
		// user's own transcript reclassify and hide the entire conversation.
		fields.isSidechain = header.IsSidechain
	}

	if header.ForkedFrom != nil && header.ForkedFrom.SessionID != "" &&
		fields.forkedFromSessionID == "" {
		fields.forkedFromSessionID = header.ForkedFrom.SessionID
		fields.forkedFromMessageUUID = header.ForkedFrom.MessageUUID
	}

	if header.CWD != "" && fields.workspaceRoot == "" {
		fields.workspaceRoot = header.CWD
	}

	if fields.model == "" {
		fields.model = assistantModel(header.Type, header.Message)
	}

	if header.CustomTitle != "" {
		fields.title = header.CustomTitle
	}

	if header.Type == EntryTypeUser && fields.title == "" &&
		strings.TrimSpace(header.Content) != "" {
		fields.title = trimTitle(header.Content)
	}

	if header.Timestamp != "" && fields.createdAt.IsZero() {
		if parsed, parseErr := time.Parse(time.RFC3339, header.Timestamp); parseErr == nil {
			fields.createdAt = parsed
		}
	}
}

// Stream yields one parsed message at a time; with IncludeToolOutputs and
// ResolveInjectedTranscripts both unset, it keeps at most one parsed message
// in memory and lets a caller reading a window stop early. With
// IncludeToolOutputs set, Stream buffers every message to attach tool results
// from later lines. With ResolveInjectedTranscripts set, Stream buffers every
// message and attaches typed spans to unframed transcript wrappers in compact
// summaries before yielding.
func (p Parser) Stream(
	path string,
	opts conversation.LoadOptions,
) iter.Seq2[transcript.Message, error] {
	if opts.IncludeToolOutputs || opts.ResolveInjectedTranscripts {
		return p.streamWithToolOutputs(path, opts)
	}

	return func(yield func(transcript.Message, error) bool) {
		file, err := openTranscriptFile(path)
		if err != nil {
			yield(emptyMessage(), err)

			return
		}

		defer func() { _ = file.Close() }()
		parseOpts := parseOptions{
			PreserveSystemPrompts: opts.IncludeSystemPrompts,
			IncludeSystemMessages: opts.IncludeSystemMessages,
			IncludeInjected:       opts.IncludeInjected,
			Tally:                 opts.HarnessTally,
		}
		lines := newTranscriptLines(file, path, lineReadBytes, 0)

		var entry TranscriptEntry

		for {
			if stop := emitLine(lines.next(), parseOpts, &entry, yield); stop {
				return
			}

			if errors.Is(lines.err, io.EOF) {
				return
			}

			if lines.err != nil {
				slog.Warn(
					"providers.claude.parser.read_line_failed",
					"concern",
					concern,
					"component",
					"claude",
					"path",
					path,
					"err",
					lines.err,
				)
				yield(emptyMessage(), fmt.Errorf("read transcript line: %w", lines.err))

				return
			}
		}
	}
}

// emitLine parses one raw transcript line and, when it is a usable turn, yields
// it. It returns true when the caller stopped the range so the stream loop can
// return. A blank or non-turn line yields nothing and does not stop the loop.
//
// Tool results the line carried are discarded here, because this path serves a
// caller that did not ask for them.
func emitLine(
	line []byte,
	opts parseOptions,
	entry *TranscriptEntry,
	yield func(transcript.Message, error) bool,
) bool {
	if len(line) == 0 {
		return false
	}

	trimmed := trimLine(line)
	if len(trimmed) == 0 {
		return false
	}

	msg, _, ok := parseLine(trimmed, opts, entry)
	if !ok {
		return false
	}

	return !yield(msg, nil)
}

func (p Parser) streamWithToolOutputs(
	path string,
	opts conversation.LoadOptions,
) iter.Seq2[transcript.Message, error] {
	return func(yield func(transcript.Message, error) bool) {
		messages, results, err := collectWithToolResults(path, opts)
		if err != nil {
			yield(emptyMessage(), err)
			return
		}

		if opts.IncludeToolOutputs {
			attachToolResults(messages, results)
		}

		for _, msg := range messages {
			if !yield(msg, nil) {
				return
			}
		}
	}
}

// collectWithToolResults reads the transcript once and returns every usable
// turn and every tool result in the file. It buffers turns because each tool
// result appears on a later line than the tool_use block it answers. With
// ResolveInjectedTranscripts set, it also indexes request provenance during
// the read and attaches typed spans to compact summaries at the end of the
// file.
func collectWithToolResults(
	path string,
	opts conversation.LoadOptions,
) ([]transcript.Message, []claudeToolResult, error) {
	file, err := openTranscriptFile(path)
	if err != nil {
		return nil, nil, err
	}

	defer func() { _ = file.Close() }()

	parseOpts := parseOptions{
		PreserveSystemPrompts: opts.IncludeSystemPrompts,
		IncludeSystemMessages: opts.IncludeSystemMessages,
		IncludeInjected:       opts.IncludeInjected,
		Tally:                 opts.HarnessTally,
	}
	messages := make([]transcript.Message, 0)
	results := make([]claudeToolResult, 0)
	var provenance *provenanceIndex
	if opts.ResolveInjectedTranscripts {
		provenance = newProvenanceIndex()
	}

	lines := newTranscriptLines(file, path, lineReadBytes, 0)

	var (
		offset int64
		entry  TranscriptEntry
	)

	for {
		line := lines.next()
		if trimmed := trimLine(line); len(trimmed) > 0 {
			message, lineResults, ok := parseLine(trimmed, parseOpts, &entry)
			results = append(results, lineResults...)
			if ok {
				messages = append(messages, message)
			}

			if provenance != nil {
				provenance.observe(trimmed, offset)
			}
		}

		offset += int64(len(line))
		if errors.Is(lines.err, io.EOF) {
			if provenance != nil {
				resolveLegacyTranscripts(file, provenance, messages, parseOpts)
			}

			return messages, results, nil
		}

		if lines.err != nil {
			slog.Warn(
				"providers.claude.parser.read_line_failed",
				"concern",
				concern,
				"component",
				"claude",
				"path",
				path,
				"err",
				lines.err,
			)

			return nil, nil, fmt.Errorf("read transcript line: %w", lines.err)
		}
	}
}

func openTranscriptFile(path string) (*os.File, error) {
	cleaned := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		slog.Warn(
			"providers.claude.parser.open_failed",
			"concern",
			concern,
			"component",
			"claude",
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("open transcript: %w", err)
	}

	root, err := os.OpenRoot(filepath.Dir(resolved))
	if err != nil {
		slog.Warn(
			"providers.claude.parser.open_failed",
			"concern",
			concern,
			"component",
			"claude",
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("open transcript: %w", err)
	}

	defer func() { _ = root.Close() }()

	file, err := root.Open(filepath.Base(resolved))
	if err != nil {
		slog.Warn(
			"providers.claude.parser.open_failed",
			"concern",
			concern,
			"component",
			"claude",
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("open transcript: %w", err)
	}

	return file, nil
}

func trimLine(line []byte) []byte {
	end := len(line)
	for end > 0 && (line[end-1] == '\n' || line[end-1] == '\r') {
		end--
	}

	return line[:end]
}

func trimTitle(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}

	title := strings.Join(fields, " ")
	if len(title) > 80 {
		return strings.TrimSpace(title[:80])
	}

	return title
}
