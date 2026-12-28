package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/providerid"
	claudeparser "goodkind.io/clyde/internal/providers/claude/parser"
	"goodkind.io/clyde/internal/transcript"
)

// resumeTranscriptLines covers each kind of line that the parser strips,
// skips, or turns into a message.
var resumeTranscriptLines = []string{
	`{"uuid":"1","sessionId":"s","type":"user","timestamp":"2026-04-24T19:00:00Z","message":{"role":"user","content":"first <system-reminder>noise</system-reminder>question"}}`,
	`{"uuid":"2","type":"assistant","timestamp":"2026-04-24T19:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"answer é"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"date"}}]}}`,
	`{"uuid":"3","type":"user","timestamp":"2026-04-24T19:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"output"}]}}`,
	``,
	`not json`,
	`{"uuid":"4","type":"assistant","timestamp":"2026-04-24T19:00:03Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"only reasoning"}]}}`,
	`{"uuid":"5","type":"user","isMeta":true,"timestamp":"2026-04-24T19:00:04Z","message":{"role":"user","content":"harness record"}}`,
	`{"uuid":"6","type":"user","timestamp":"2026-04-24T19:00:05Z","message":{"role":"user","content":"typed\nUserPromptSubmit hook additional context: injected"}}`,
	`{"uuid":"7","type":"system","subtype":"compact_boundary","content":"Compacted","timestamp":"2026-04-24T19:00:06Z","compactMetadata":{"trigger":"manual","preTokens":10}}`,
	`{"uuid":"8","type":"user","isCompactSummary":true,"isVisibleInTranscriptOnly":true,"timestamp":"2026-04-24T19:00:07Z","message":{"role":"user","content":"summary of the session"}}`,
	`{"uuid":"9","type":"user","timestamp":"2026-04-24T19:00:08Z","message":{"role":"user","content":"<system-reminder>only noise</system-reminder>"}}`,
	`{"uuid":"10","type":"assistant","timestamp":"2026-04-24T19:00:09Z","message":{"role":"assistant","content":[{"type":"text","text":"last"}]}}`,
}

func smallTranscript() string {
	return strings.Join(resumeTranscriptLines, "\n") + "\n"
}

// observedResumeIndex records what each load of the worker parsed.
type observedResumeIndex struct {
	*conversation.Index
	loads []conversation.ResumedMessages
}

func (index *observedResumeIndex) LoadResumedMessages(
	record conversation.Record,
	point conversation.ResumePoint,
	opts conversation.LoadOptions,
) (conversation.ResumedMessages, bool, error) {
	loaded, supported, err := index.Index.LoadResumedMessages(record, point, opts)
	index.loads = append(index.loads[:0], loaded)

	return loaded, supported, err
}

func (index *observedResumeIndex) last(t testing.TB) conversation.ResumedMessages {
	t.Helper()

	if len(index.loads) == 0 {
		t.Fatal("the worker did not call LoadResumedMessages")
	}

	return index.loads[len(index.loads)-1]
}

func newResumeWorker(
	t testing.TB,
	kinds conversation.ContentKindSet,
) (*conversationSemanticSyncWorker, *observedResumeIndex, conversation.Record) {
	t.Helper()

	registry := conversation.NewRegistry()
	registry.Register(claudeparser.New())
	index := &observedResumeIndex{
		Index: conversation.NewIndex(registry, config.ConversationConfig{}),
	}
	worker := newConversationSemanticSyncWorker(
		index,
		staticSemanticSyncClient(&fakeConversationSemanticClient{}),
		"collection-test",
		semanticTestLogger(),
		kinds,
	)
	record := semanticTestRecord("claude:s")
	record.Provider = providerid.ProviderClaude
	record.ArtifactPath = filepath.Join(t.TempDir(), "transcript.jsonl")

	return worker, index, record
}

// fullSemanticLoad builds the documents with the ordinary whole-file load.
func fullSemanticLoad(
	t testing.TB,
	index *conversation.Index,
	record conversation.Record,
	kinds conversation.ContentKindSet,
) SemanticConversationDocuments {
	t.Helper()

	var tally transcript.HarnessStrips
	options := SemanticConversationLoadOptions(kinds)
	options.HarnessTally = &tally

	messages, err := index.LoadMessagesWithOptions(record, options)
	if err != nil {
		t.Fatal(err)
	}

	built, err := BuildSemanticConversationDocuments(record, messages, kinds)
	if err != nil {
		t.Fatal(err)
	}

	built.InjectedStripped = tally.Injected
	built.SystemStripped = tally.System

	return built
}

func writeResumeTranscript(t testing.TB, record conversation.Record, content []byte) {
	t.Helper()

	if err := os.WriteFile(record.ArtifactPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// requireFullLoadEquality loads through the worker and compares every field
// with the whole-file load.
func requireFullLoadEquality(
	t testing.TB,
	worker *conversationSemanticSyncWorker,
	index *observedResumeIndex,
	record conversation.Record,
) SemanticConversationDocuments {
	t.Helper()

	got, err := worker.loadDocs(t.Context(), record)
	if err != nil {
		t.Fatal(err)
	}

	want := fullSemanticLoad(t, index.Index, record, worker.contentKinds)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resumed documents = %+v, want %+v", got, want)
	}

	if SemanticProjectionHash(got.Docs) != SemanticProjectionHash(want.Docs) {
		t.Fatal("the projection hash differs from the full load")
	}

	return got
}

func TestResumedLoadEqualsFullLoadAtEveryCut(t *testing.T) {
	content := []byte(smallTranscript())
	cuts := make([]int, 0)
	start := 0

	for _, line := range resumeTranscriptLines {
		end := start + len(line)
		// The cuts are inside the line, before its newline, and after it.
		cuts = append(cuts, start+len(line)/2, end, end+1)
		start = end + 1
	}

	everyLoadedKind := conversation.NewContentKindSet(
		conversation.ContentKindChat,
		conversation.ContentKindThinking,
		conversation.ContentKindToolCalls,
		conversation.ContentKindSystemPrompts,
		conversation.ContentKindSystemMessages,
		conversation.ContentKindInjected,
	)
	for name, kinds := range map[string]conversation.ContentKindSet{
		"default kinds":   semanticTestContentKinds(),
		"every load kind": everyLoadedKind,
	} {
		for _, cut := range cuts {
			t.Run(
				fmt.Sprintf("%s at byte %d", name, cut),
				func(t *testing.T) {
					worker, index, record := newResumeWorker(t, kinds)
					writeResumeTranscript(t, record, content[:cut])

					first := requireFullLoadEquality(t, worker, index, record)
					firstHash := SemanticProjectionHash(first.Docs)
					completeLines := bytes.Count(content[:cut], []byte("\n"))

					writeResumeTranscript(t, record, content)
					requireFullLoadEquality(t, worker, index, record)

					loaded := index.last(t)
					if loaded.Resumed != (completeLines > 0) {
						t.Fatalf(
							"resumed = %v after %d complete lines",
							loaded.Resumed,
							completeLines,
						)
					}

					if want := len(
						resumeTranscriptLines,
					) - completeLines; loaded.ParsedLines != want {
						t.Fatalf("parsed lines = %d, want %d", loaded.ParsedLines, want)
					}

					if SemanticProjectionHash(first.Docs) != firstHash {
						t.Fatal("the second load changed the documents of the first load")
					}
				},
			)
		}
	}
}

func TestResumedLoadParsesEverythingAfterAnUnsafeChange(t *testing.T) {
	content := []byte(smallTranscript())

	for name, change := range map[string]func(*testing.T, *conversation.Record){
		"changed prefix byte": func(t *testing.T, record *conversation.Record) {
			changed := bytes.Replace(content, []byte("question"), []byte("Question"), 1)
			writeResumeTranscript(t, *record, changed)
		},
		"truncated file": func(t *testing.T, record *conversation.Record) {
			writeResumeTranscript(t, *record, content[:len(resumeTranscriptLines[0])+1])
		},
		"workspace": func(_ *testing.T, record *conversation.Record) {
			record.WorkspaceRoot = "/repo/moved"
		},
		"archived": func(_ *testing.T, record *conversation.Record) { record.Archived = true },
		"parent": func(_ *testing.T, record *conversation.Record) {
			record.Lineage = &conversation.Lineage{
				Kind:              conversation.ConversationLineageKindFork,
				ParentProvider:    providerid.ProviderClaude,
				ParentNativeID:    "parent",
				ParentMessageUUID: "",
			}
		},
	} {
		t.Run(
			name,
			func(t *testing.T) {
				worker, index, record := newResumeWorker(t, semanticTestContentKinds())
				writeResumeTranscript(t, record, content)
				requireFullLoadEquality(t, worker, index, record)

				change(t, &record)
				requireFullLoadEquality(t, worker, index, record)

				if loaded := index.last(t); loaded.Resumed || loaded.ParsedLines == 0 {
					t.Fatalf(
						"resumed = %v with %d parsed lines, want a full parse",
						loaded.Resumed,
						loaded.ParsedLines,
					)
				}
			},
		)
	}
}

func TestResumedLoadParsesNoLineAfterModificationTimeChange(t *testing.T) {
	worker, index, record := newResumeWorker(t, semanticTestContentKinds())
	writeResumeTranscript(t, record, []byte(smallTranscript()))
	requireFullLoadEquality(t, worker, index, record)

	modified := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(record.ArtifactPath, modified, modified); err != nil {
		t.Fatal(err)
	}

	requireFullLoadEquality(t, worker, index, record)

	if loaded := index.last(t); !loaded.Resumed || loaded.ParsedLines != 0 {
		t.Fatalf("resumed = %v with %d parsed lines, want zero", loaded.Resumed, loaded.ParsedLines)
	}
}

func TestResumeStoreStaysWithinBoundAndIndex(t *testing.T) {
	entry := func(text string) semanticResumeEntry {
		built := emptySemanticDocuments()
		message := transcript.Message{Role: "user", Text: text}

		projection := newSemanticProjection(
			semanticTestRecord("claude:s"),
			semanticTestContentKinds(),
		)
		if err := projection.appendMessages(
			&built,
			0,
			[]transcript.Message{message},
			semanticTestContentKinds(),
		); err != nil {
			t.Fatal(err)
		}

		var kept semanticResumeEntry
		kept.built = built

		return kept
	}
	one := entry(strings.Repeat("x", 1000))
	store := newSemanticResumeStore(2 * one.estimatedBytes())
	store.put("first", one)
	store.put("second", one)
	store.put("third", one)
	store.put("large", entry(strings.Repeat("x", 10000)))

	for conversationID, want := range map[string]bool{
		"first":  false,
		"second": true,
		"third":  true,
		"large":  false,
	} {
		if _, found := store.get(conversationID); found != want {
			t.Fatalf("%s kept = %v, want %v", conversationID, found, want)
		}
	}

	store.retain(map[string]bool{"third": true})

	if len(store.kept) != 1 || store.totalBytes != one.estimatedBytes() {
		t.Fatalf("kept %d entries with %d bytes after prune", len(store.kept), store.totalBytes)
	}
}

// largeTranscript returns a transcript of about 88 MB and the block of lines
// that it repeats.
func largeTranscript() (content string, block string) {
	const (
		transcriptBytes = 88 << 20
		outputLineIndex = 2
	)

	largeOutput := strings.Repeat("output line of a tool ", 1000)
	outputLine := resumeTranscriptLines[outputLineIndex]
	lines := []string{strings.Replace(outputLine, "output", largeOutput, 1)}

	for _, line := range resumeTranscriptLines {
		// The parser logs each malformed line, which adds to the measured time.
		if strings.HasPrefix(line, "{") {
			lines = append(lines, line)
		}
	}

	block = strings.Join(lines, "\n") + "\n"

	return strings.Repeat(block, transcriptBytes/len(block)), block
}

// BenchmarkGrowingTranscriptLoad compares a load of a large transcript that
// gained a few lines with and without its resume point. The first load uses
// the resume contract and has no earlier point.
func BenchmarkGrowingTranscriptLoad(b *testing.B) {
	prefix, block := largeTranscript()
	worker, index, record := newResumeWorker(b, semanticTestContentKinds())
	writeResumeTranscript(b, record, []byte(prefix))
	if _, err := worker.loadDocs(b.Context(), record); err != nil {
		b.Fatal(err)
	}

	grown, found := worker.resume.get(record.ID)
	if !found {
		b.Fatal("the worker did not keep the resume point")
	}

	b.Logf("kept documents use an estimated %d bytes", grown.estimatedBytes())
	writeResumeTranscript(b, record, []byte(prefix+block))

	fileBytes := float64(len(prefix) + len(block))

	b.Run(
		"full",
		func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				fullSemanticLoad(b, index.Index, record, worker.contentKinds)
			}

			b.ReportMetric(fileBytes, "read-B/op")
			b.ReportMetric(fileBytes, "parsed-B/op")
		},
	)
	b.Run(
		"first",
		func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				worker.resume.retain(nil)

				if _, err := worker.loadDocs(b.Context(), record); err != nil {
					b.Fatal(err)
				}
			}

			b.ReportMetric(fileBytes, "read-B/op")
			b.ReportMetric(fileBytes, "parsed-B/op")
		},
	)
	b.Run(
		"resumed",
		func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				worker.resume.put(record.ID, grown)

				if _, err := worker.loadDocs(b.Context(), record); err != nil {
					b.Fatal(err)
				}
			}

			if !index.last(b).Resumed {
				b.Fatal("the load did not resume")
			}

			// The digest check reads the unchanged bytes without parsing them.
			b.ReportMetric(fileBytes, "read-B/op")
			b.ReportMetric(float64(len(block)), "parsed-B/op")
		},
	)
}
