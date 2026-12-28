package parser

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/reorienttag"
	"goodkind.io/clyde/internal/transcript"
)

type namedLoadOptions struct {
	name string
	opts conversation.LoadOptions
}

// equalityOptions covers the option sets of the search, reorient, and export
// loads.
func equalityOptions() []namedLoadOptions {
	var search, toolSearch, reorient, reorientTools, export, wholeExport conversation.LoadOptions
	toolSearch.IncludeToolOutputs = true
	reorient.IncludeSystemMessages = true
	reorientTools = reorient
	reorientTools.IncludeToolOutputs = true
	export = reorientTools
	export.ResolveInjectedTranscripts = true
	wholeExport = export
	wholeExport.IncludeInjected = true
	wholeExport.IncludeSystemPrompts = true

	return []namedLoadOptions{
		{name: "search", opts: search},
		{name: "search with tools", opts: toolSearch},
		{name: "reorient", opts: reorient},
		{name: "reorient with tools", opts: reorientTools},
		{name: "export", opts: export},
		{name: "whole export", opts: wholeExport},
	}
}

func userLine(uuid string, extra string, content string) string {
	return `{"uuid":"` + uuid + `","sessionId":"s","type":"user",` + extra +
		`"timestamp":"2026-04-24T19:00:00Z","message":{"role":"user","content":` + content + `}}`
}

func assistantLine(uuid string, content string) string {
	return `{"uuid":"` + uuid + `","parentUuid":"p","type":"assistant",` +
		`"timestamp":"2026-04-24T19:00:01Z","message":{"id":"m","role":"assistant","content":` +
		content + `}}`
}

// equalityLines covers each kind of line that the parser reads, strips, or
// skips.
func equalityLines() []string {
	const summary = `"isCompactSummary":true,`

	thought := reorienttag.Segment{
		Role: reorienttag.SegmentRoleAssistant,
		Kind: reorienttag.SegmentKindThinking,
		Text: "reasoning\n\n",
	}
	// The collapsed blank lines make this wrapper unreadable without the
	// source record.
	legacy := strings.ReplaceAll(
		framedTranscriptV2([]reorienttag.Segment{thought}),
		"\n\n\n",
		"\n\n",
	)
	framed := reorienttag.FramedTranscript([]reorienttag.Segment{
		thought,
		{
			Role: reorienttag.SegmentRoleUser,
			Kind: reorienttag.SegmentKindChat,
			Text: "kept <System-Reminder>a</system-reminder> </segment:0>",
		},
		{
			Role: reorienttag.SegmentRoleUser,
			Kind: reorienttag.SegmentKindChat,
			Text: "<system-reminder>dropped</system-reminder>",
		},
	})
	emptied := reorienttag.FramedTranscript([]reorienttag.Segment{
		{
			Role: reorienttag.SegmentRoleUser,
			Kind: reorienttag.SegmentKindChat,
			Text: "<system-reminder>dropped</system-reminder>",
		},
	})

	return []string{
		userLine("1", "", `"first <system-reminder>noise</system-reminder>question \u00e9"`),
		assistantLine(
			"2",
			`[{"type":"text","text":" answer "},{"type":"tool_use","id":"t1",`+
				`"name":"Bash","input":{"command":"date"}},{"type":"tool_use","id":"t2",`+
				`"name":"Read","input":null}]`,
		),
		userLine(
			"3",
			`"toolUseResult":{"stdout":"output"},`,
			`[{"type":"tool_result","tool_use_id":"t1","content":"output"}]`,
		),
		userLine(
			"4",
			"",
			` [{"type":"text","text":"typed"},{"type":"tool_result",`+
				`"tool_use_id":"t2","is_error":true,"content":[{"type":"text","text":"a"},`+
				`{"type":"image"},{"type":"text","text":"b"}]}]`,
		),
		"",
		"not json",
		`{"uuid":"broken","type":"user","message":{"role":"user","content":"cut`,
		`["not an object"]`,
		assistantLine(
			"thought",
			`[{"type":"thinking","thinking":`+
				strconv.Quote(thought.Text)+`}]`,
		),
		userLine("5", `"isMeta":true,`, `"harness record"`),
		userLine("6", "", `"typed\nUserPromptSubmit hook additional context: injected"`),
		userLine("7", "", `"<task-notification>only noise</task-notification>"`),
		// The legacy resolver rejects these contents in a record with a UUID.
		userLine("", "", `null`),
		userLine("", "", `{"type":"text"}`),
		userLine("", "", `[{"type":"text","text":7}]`),
		userLine("11", `"isMeta":"wrong type",`, `"tolerated field"`),
		`{"uuid":"12","type":"user"}`,
		`{"uuid":"13","type":"system","subtype":"compact_boundary","content":"Compacted",` +
			`"compactMetadata":{"trigger":"manual","preTokens":10,"postTokens":4}}`,
		`{"uuid":"14","type":"system","subtype":"microcompact_boundary","content":"Micro",` +
			`"microcompactMetadata":{"trigger":"auto","compactedToolIds":["t1"]}}`,
		`{"uuid":"15","type":"system","subtype":"turn_duration","durationMs":5}`,
		userLine(
			"16",
			summary+`"summarizeMetadata":{"messagesSummarized":3},`,
			strconv.Quote("before\n\n"+framed+"\n\nafter <bash-input>x</bash-input>"),
		),
		userLine("17", summary, strconv.Quote("only\n\n"+emptied)),
		userLine("18", summary, `[{"type":"text","text":"block summary"}]`),
		`{"type":"api-request-blob","hash":"h1","message":{"role":"user","content":"x"}}`,
		`{"type":"api-request","id":"r1","keep":0,"tail":["h1"]}`,
		userLine("legacy", summary, strconv.Quote("intro\n\n"+legacy+"\n\noutro")),
		assistantLine("19", `[{"type":"text","text":"last"}]`),
	}
}

type namedTranscript struct {
	name string
	data string
}

func equalityTranscripts() []namedTranscript {
	lines := equalityLines()
	small := strings.Join(lines, "\n") + "\n"
	padding := strings.Repeat("long text ", scanBufferMax/8)
	longLines := []string{
		lines[0],
		userLine("long", "", `"`+padding+`<system-reminder>x</system-reminder>"`),
		lines[1],
		userLine(
			"long result",
			"",
			`[{"type":"tool_result","tool_use_id":"t1","content":"`+
				padding+`"}]`,
		),
		lines[len(lines)-1],
	}

	return []namedTranscript{
		{name: "small", data: small},
		{name: "empty", data: ""},
		{name: "without final newline", data: strings.TrimSuffix(small, "\n")},
		{name: "malformed last line", data: small + `{"uuid":"20","type":"us`},
		{name: "CRLF", data: strings.ReplaceAll(small, "\n", "\r\n")},
		{name: "line above 4 MiB", data: strings.Join(longLines, "\n") + "\n" + small},
	}
}

func writeEqualityTranscript(t testing.TB, data string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	return path
}

// streamMessages keeps every message until the load ends, so a message that
// refers to a reused buffer differs from the reference.
func streamMessages(path string, opts conversation.LoadOptions) ([]transcript.Message, error) {
	var messages []transcript.Message

	for message, err := range New().Stream(path, opts) {
		if err != nil {
			return nil, err
		}

		messages = append(messages, message)
	}

	return messages, nil
}

func TestStreamEqualsReferenceParser(t *testing.T) {
	t.Parallel()

	for _, example := range equalityTranscripts() {
		path := writeEqualityTranscript(t, example.data)

		for _, set := range equalityOptions() {
			t.Run(
				example.name+"/"+set.name,
				func(t *testing.T) {
					t.Parallel()

					var gotTally, wantTally transcript.HarnessStrips

					opts := set.opts
					opts.HarnessTally = &wantTally
					want, err := referenceLoad(path, opts)
					if err != nil {
						t.Fatalf("reference load: %v", err)
					}

					opts.HarnessTally = &gotTally
					got, err := streamMessages(path, opts)
					if err != nil {
						t.Fatalf("stream: %v", err)
					}

					if !reflect.DeepEqual(got, want) {
						t.Fatalf("messages differ:\ngot  %d\nwant %d", len(got), len(want))
					}

					if gotTally != wantTally {
						t.Fatalf("strip counts = %+v, want %+v", gotTally, wantTally)
					}

					if opts.ResolveInjectedTranscripts && example.name == "small" {
						requireResolvedSpan(t, got)
					}
				},
			)
		}
	}
}

// requireResolvedSpan proves that the fixture reads old lines through the
// offsets of the provenance index.
func requireResolvedSpan(t *testing.T, messages []transcript.Message) {
	t.Helper()

	for _, message := range messages {
		if message.UUID != "legacy" {
			continue
		}

		if len(message.Compaction.ContextItems[0].Message.Content[0].TranscriptSpans) != 1 {
			t.Fatal("the parser did not resolve the legacy transcript")
		}

		return
	}

	t.Fatal("the legacy summary is missing")
}

func TestLoadResumedEqualsReferenceParser(t *testing.T) {
	t.Parallel()

	for _, example := range equalityTranscripts() {
		path := writeEqualityTranscript(t, example.data)
		data := []byte(example.data)

		for _, prefixLines := range []int{0, 1, 5} {
			offset := 0

			for range prefixLines {
				offset += bytes.IndexByte(data[offset:], '\n') + 1
			}

			point := conversation.ResumePoint{
				CompleteOffset: int64(offset),
				MessageCount:   prefixLines,
				Digest:         sha256.Sum256(data[:offset]),
			}
			if offset == 0 {
				point.MessageCount = 0
			}

			for _, set := range equalityOptions() {
				if set.opts.IncludeToolOutputs {
					continue
				}

				name := fmt.Sprintf("%s/%d/%s", example.name, prefixLines, set.name)
				t.Run(
					name,
					func(t *testing.T) {
						t.Parallel()

						digest := sha256.New()
						digest.Write(data[:offset])
						want, err := referenceLoadLines(
							bytes.NewReader(data[offset:]),
							point,
							digest,
							set.opts,
						)
						if err != nil {
							t.Fatalf("reference load: %v", err)
						}

						want.Resumed = offset > 0
						got, supported, err := New().LoadResumed(path, point, set.opts)
						if err != nil || !supported {
							t.Fatalf("LoadResumed supported=%v err=%v", supported, err)
						}

						if !reflect.DeepEqual(got, want) {
							t.Fatalf(
								"resumed load differs: next %+v, want %+v",
								got.Next,
								want.Next,
							)
						}
					},
				)
			}
		}
	}
}

const benchmarkRepeats = 400

// BenchmarkLoadTranscript loads one generated transcript with short lines,
// lines above the read buffer, and tool results.
func BenchmarkLoadTranscript(b *testing.B) {
	lines := equalityLines()
	lines = append(
		lines,
		userLine("text", "", `"`+strings.Repeat("typed words ", 1000)+`"`),
		userLine(
			"result",
			"",
			`[{"type":"tool_result","tool_use_id":"t1","content":"`+
				strings.Repeat("tool output ", 10000)+`"}]`,
		),
	)
	data := strings.Repeat(strings.Join(lines, "\n")+"\n", benchmarkRepeats)
	path := writeEqualityTranscript(b, data)

	for _, set := range equalityOptions() {
		b.Run(
			set.name+"/before",
			func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()

				for b.Loop() {
					if _, err := referenceLoad(path, set.opts); err != nil {
						b.Fatal(err)
					}
				}
			},
		)
		b.Run(
			set.name+"/after",
			func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()

				for b.Loop() {
					if _, err := streamMessages(path, set.opts); err != nil {
						b.Fatal(err)
					}
				}
			},
		)
	}
}

// BenchmarkParseLine parses one line of each content shape.
func BenchmarkParseLine(b *testing.B) {
	body := strings.Repeat("content words ", 2000)

	for _, example := range []struct{ name, line string }{
		{name: "typed", line: userLine("1", "", `"`+body+`"`)},
		{
			name: "tool result",
			line: userLine(
				"2",
				"",
				`[{"type":"tool_result","tool_use_id":"t1","content":"`+body+`"}]`,
			),
		},
		{name: "summary", line: userLine("3", `"isCompactSummary":true,`, `"`+body+`"`)},
	} {
		line := []byte(example.line)

		var opts parseOptions

		b.Run(
			example.name+"/before",
			func(b *testing.B) {
				b.ReportAllocs()

				for b.Loop() {
					referenceParseLine(line, opts)
				}
			},
		)
		b.Run(
			example.name+"/after",
			func(b *testing.B) {
				var entry TranscriptEntry

				b.ReportAllocs()

				for b.Loop() {
					parseLine(line, opts, &entry)
				}
			},
		)
	}
}

// BenchmarkStripSummaryText strips one summary that contains a long framed
// transcript.
func BenchmarkStripSummaryText(b *testing.B) {
	const segmentCount = 200

	segments := make([]reorienttag.Segment, segmentCount)
	for index := range segments {
		segments[index] = reorienttag.Segment{
			Role: reorienttag.SegmentRoleAssistant,
			Kind: reorienttag.SegmentKindChat,
			Text: strings.Repeat("retained words ", 100),
		}
	}

	text := "before\n\n" + reorienttag.FramedTranscript(segments) + "\n\nafter"

	var opts parseOptions

	b.Run(
		"before",
		func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				referenceStripSummaryText(text, opts)
			}
		},
	)
	b.Run(
		"after",
		func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				stripSummaryText(text, opts)
			}
		},
	)
}
