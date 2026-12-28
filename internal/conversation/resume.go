package conversation

import (
	"crypto/sha256"

	"goodkind.io/clyde/internal/transcript"
)

// ResumePoint marks the end of the last newline-terminated line that one
// load parsed. The zero value requests a parse from the first byte.
type ResumePoint struct {
	// CompleteOffset is the first byte after the last complete line.
	CompleteOffset int64
	// MessageCount is the count of messages before CompleteOffset.
	MessageCount int
	// Digest is the SHA-256 digest of the bytes before CompleteOffset.
	Digest [sha256.Size]byte
}

// ResumedMessages is the result of one resumed load. Complete messages come
// from newline-terminated lines. Trailing messages come from an unterminated
// last line, which the next load parses again.
type ResumedMessages struct {
	// Resumed reports that the digest matched, so Complete continues at the
	// message count of the requested point. When false, Complete starts at
	// the first message of the artifact.
	Resumed bool
	// ParsedLines counts the lines that this load parsed.
	ParsedLines    int
	Complete       []transcript.Message
	CompleteStrips transcript.HarnessStrips
	Trailing       []transcript.Message
	TrailingStrips transcript.HarnessStrips
	// Next is the resume point after Complete.
	Next ResumePoint
}

// ResumableParser is implemented by a parser that can continue a load of an
// append-only artifact. It differs from [MultiConversationScan], which
// returns records instead of messages and does not verify earlier bytes.
type ResumableParser interface {
	Parser
	// LoadResumed verifies the bytes before the point and parses only the
	// bytes after it. When verification fails, it parses the whole artifact.
	// The second result is false when the options need context from other
	// lines, and the caller must then use Stream. The strip counts are in
	// the result, and LoadResumed does not write opts.HarnessTally.
	LoadResumed(path string, point ResumePoint, opts LoadOptions) (ResumedMessages, bool, error)
}

// LoadResumedMessages continues a load of the record's artifact from point.
//
// The second result is false when the record's parser cannot resume under the
// supplied options. The caller must then use [Index.LoadMessagesWithOptions].
// A parser panic becomes an error, as it does in [CollectMessages].
//
// Example point after two messages in 4096 bytes:
//
//	ResumePoint{CompleteOffset: 4096, MessageCount: 2, Digest: digest}
//
// Example result when the artifact gained one line with one message:
//
//	ResumedMessages{Resumed: true, ParsedLines: 1, Complete: messages}
func (idx *Index) LoadResumedMessages(
	record Record,
	point ResumePoint,
	opts LoadOptions,
) (ResumedMessages, bool, error) {
	var loaded ResumedMessages
	parser, err := idx.registry.Lookup(record.Provider)
	if err != nil {
		return loaded, true, parserLookupFailure(record, err)
	}

	resumable, ok := parser.(ResumableParser)
	if !ok {
		return loaded, false, nil
	}

	var failure error
	supported := false

	func() {
		defer containParserPanic(&loaded.Complete, &failure)

		loaded, supported, failure = resumable.LoadResumed(record.ArtifactPath, point, opts)
	}()

	if failure != nil {
		var empty ResumedMessages

		return empty, true, loadFailure(record, failure)
	}

	return loaded, supported, nil
}
