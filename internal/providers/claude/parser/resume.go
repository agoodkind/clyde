package parser

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/transcript"
)

// resumeReadBytes is the size of one read while a load verifies old bytes.
const resumeReadBytes = 256 * 1024

var (
	_ conversation.ResumableParser       = (*Parser)(nil)
	_ conversation.StampIdentifiedParser = (*Parser)(nil)
)

// FileStampIdentifies reports whether the transcript file alone determines the
// messages of the record.
//
// The result is always true because Stream reads only the transcript file.
// Only ResolveInjectedTranscripts reads the transcript of a parent.
//
// Example record:
//
//	conversation.Record{ArtifactPath: "/home/user/.claude/projects/repo/s.jsonl"}
//
// Result:
//
//	true
func (Parser) FileStampIdentifies(conversation.Record) bool {
	return true
}

// LoadResumed parses the lines after point when the earlier bytes match the
// digest of point. Otherwise it parses the whole transcript.
//
// Tool outputs and injected transcripts need other lines. LoadResumed returns
// false as its second result when the options request either of them.
//
// Example point after two messages in 4096 bytes:
//
//	ResumePoint{CompleteOffset: 4096, MessageCount: 2, Digest: digest}
//
// Example result when the transcript gained one line with one message:
//
//	ResumedMessages{Resumed: true, ParsedLines: 1, Complete: messages}
func (Parser) LoadResumed(
	path string,
	point conversation.ResumePoint,
	opts conversation.LoadOptions,
) (conversation.ResumedMessages, bool, error) {
	var empty conversation.ResumedMessages
	if opts.IncludeToolOutputs || opts.ResolveInjectedTranscripts {
		return empty, false, nil
	}

	file, err := openTranscriptFile(path)
	if err != nil {
		return empty, true, err
	}

	defer func() { _ = file.Close() }()

	digest := sha256.New()
	resumed, err := prefixMatches(file, path, point, digest)
	if err != nil {
		return empty, true, err
	}

	if !resumed {
		point = conversation.ResumePoint{
			CompleteOffset: 0,
			MessageCount:   0,
			Digest:         [sha256.Size]byte{},
		}
		digest.Reset()
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return empty, true, resumeReadFailure(path, err)
		}
	}

	loaded, err := loadLines(file, path, point, digest, opts)
	if err != nil {
		return empty, true, err
	}

	loaded.Resumed = resumed

	return loaded, true, nil
}

// prefixMatches reads the bytes before the point into digest and compares
// the result. It leaves the file at the point when the digests are equal.
func prefixMatches(
	file *os.File,
	path string,
	point conversation.ResumePoint,
	digest hash.Hash,
) (bool, error) {
	if point.CompleteOffset <= 0 {
		return false, nil
	}

	copied, err := io.CopyBuffer(
		digest,
		io.LimitReader(file, point.CompleteOffset),
		make([]byte, resumeReadBytes),
	)
	if err != nil {
		return false, resumeReadFailure(path, err)
	}

	if copied < point.CompleteOffset {
		return false, nil
	}

	return [sha256.Size]byte(digest.Sum(nil)) == point.Digest, nil
}

// loadLines parses every line from the current position of the file. It adds
// each complete line to digest, which must already cover the bytes before
// the point.
func loadLines(
	file io.Reader,
	path string,
	point conversation.ResumePoint,
	digest hash.Hash,
	opts conversation.LoadOptions,
) (conversation.ResumedMessages, error) {
	var loaded conversation.ResumedMessages
	parseOpts := parseOptions{
		PreserveSystemPrompts: opts.IncludeSystemPrompts,
		IncludeSystemMessages: opts.IncludeSystemMessages,
		IncludeInjected:       opts.IncludeInjected,
		Tally:                 &loaded.CompleteStrips,
	}
	lines := newTranscriptLines(file, path, resumeReadBytes, 0)

	var entry TranscriptEntry

	for {
		line := lines.next()
		if len(line) > 0 {
			loaded.ParsedLines++
		}

		if errors.Is(lines.err, io.EOF) {
			parseOpts.Tally = &loaded.TrailingStrips
			loaded.Trailing = appendLineMessage(loaded.Trailing, line, parseOpts, &entry)
			loaded.Next = conversation.ResumePoint{
				CompleteOffset: point.CompleteOffset,
				MessageCount:   point.MessageCount + len(loaded.Complete),
				Digest:         [sha256.Size]byte(digest.Sum(nil)),
			}

			return loaded, nil
		}

		if lines.err != nil {
			var empty conversation.ResumedMessages

			return empty, resumeReadFailure(path, lines.err)
		}

		loaded.Complete = appendLineMessage(loaded.Complete, line, parseOpts, &entry)
		_, _ = digest.Write(line)
		point.CompleteOffset += int64(len(line))
	}
}

func appendLineMessage(
	messages []transcript.Message,
	line []byte,
	opts parseOptions,
	entry *TranscriptEntry,
) []transcript.Message {
	emitLine(
		line,
		opts,
		entry,
		func(message transcript.Message, _ error) bool {
			messages = append(messages, message)

			return true
		},
	)

	return messages
}

func resumeReadFailure(path string, err error) error {
	slog.Warn(
		"providers.claude.parser.read_line_failed",
		"concern",
		concern,
		"component",
		"claude",
		"path",
		path,
		"err",
		err,
	)

	return fmt.Errorf("read transcript line: %w", err)
}
