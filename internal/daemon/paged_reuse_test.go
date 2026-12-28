package daemon

import (
	"iter"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	claudeparser "goodkind.io/clyde/internal/providers/claude/parser"
	"goodkind.io/clyde/internal/transcript"
)

const reusePageBytes = 40

// countedClaudeParser counts parses and keeps every optional contract.
type countedClaudeParser struct {
	claudeparser.Parser
	parses *atomic.Int64
}

func (parser countedClaudeParser) Stream(
	path string,
	opts conversation.LoadOptions,
) iter.Seq2[transcript.Message, error] {
	parser.parses.Add(1)

	return parser.Parser.Stream(path, opts)
}

// rebuildingClaudeParser hides the optional contracts, and each page call
// then renders the snapshot again.
type rebuildingClaudeParser struct {
	conversation.Parser
}

// newReuseIndexes returns one index with snapshot reuse and one without it.
func newReuseIndexes(
	t testing.TB,
	content string,
) (reusing *conversation.Index, rebuilding *conversation.Index, parses *atomic.Int64, path string) {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	directory := filepath.Join(home, ".claude", "projects", "repo")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}

	path = filepath.Join(directory, "s.jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	parses = &atomic.Int64{}
	indexes := make([]*conversation.Index, 0)

	for _, parser := range []conversation.Parser{
		countedClaudeParser{Parser: claudeparser.New(), parses: parses},
		rebuildingClaudeParser{Parser: claudeparser.New()},
	} {
		registry := conversation.NewRegistry()
		registry.Register(parser)

		index := conversation.NewIndex(registry, config.ConversationConfig{})
		if err := index.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		indexes = append(indexes, index)
	}

	return indexes[0], indexes[1], parses, path
}

func requireEqualPage(
	t *testing.T,
	reusing *conversation.Index,
	rebuilding *conversation.Index,
	options conversation.ReorientOptions,
	cursor string,
) conversation.ReorientPage {
	t.Helper()

	got, err := reusing.ReorientPage(t.Context(), options, cursor, reusePageBytes)
	if err != nil {
		t.Fatal(err)
	}

	want, err := rebuilding.ReorientPage(t.Context(), options, cursor, reusePageBytes)
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("page = %+v, want %+v", got, want)
	}

	return got
}

func TestReorientPagesReuseOneParse(t *testing.T) {
	reusing, rebuilding, parses, path := newReuseIndexes(t, smallTranscript())

	for name, options := range map[string]conversation.ReorientOptions{
		"recovered history": {ConversationID: "claude:s"},
		"line cap":          {ConversationID: "claude:s", MaxLines: 3, SyntheticPreCompact: true},
		"tool outputs": {
			ConversationID:      path,
			IncludeToolOutputs:  true,
			SyntheticPreCompact: true,
		},
	} {
		t.Run(
			name,
			func(t *testing.T) {
				parses.Store(0)

				cursor := ""
				pages := 0

				for {
					page := requireEqualPage(t, reusing, rebuilding, options, cursor)
					pages++

					if page.NextCursor == "" {
						break
					}

					cursor = page.NextCursor
				}

				if pages < 2 {
					t.Fatalf("pages = %d, want several", pages)
				}

				if parses.Load() != 1 {
					t.Fatalf("parses = %d for %d pages, want 1", parses.Load(), pages)
				}
			},
		)
	}
}

func TestReorientPageParsesAgainAfterAppend(t *testing.T) {
	reusing, rebuilding, parses, path := newReuseIndexes(t, smallTranscript())
	options := conversation.ReorientOptions{ConversationID: "claude:s", SyntheticPreCompact: true}
	first := requireEqualPage(t, reusing, rebuilding, options, "")

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	appended := strings.ReplaceAll(resumeTranscriptLines[1], "answer", "appended answer")
	if _, err := file.WriteString(appended + "\n"); err != nil {
		t.Fatal(err)
	}

	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	second := requireEqualPage(t, reusing, rebuilding, options, first.NextCursor)
	if second.TotalBytes <= first.TotalBytes {
		t.Fatalf(
			"total bytes = %d after append, want more than %d",
			second.TotalBytes,
			first.TotalBytes,
		)
	}

	requireEqualPage(t, reusing, rebuilding, options, second.NextCursor)

	if parses.Load() != 2 {
		t.Fatalf("parses = %d, want one before and one after the append", parses.Load())
	}
}

// TestConcurrentReorientPagesKeepOwnWarnings uses a stale cursor, because
// each such call appends a warning to the snapshot warnings.
func TestConcurrentReorientPagesKeepOwnWarnings(t *testing.T) {
	reusing, rebuilding, _, _ := newReuseIndexes(t, smallTranscript())
	// The line cap adds a warning to the snapshot itself.
	options := conversation.ReorientOptions{ConversationID: "claude:s", MaxLines: 3}
	const staleCursor = "eyJmIjoic3RhbGUiLCJvIjoyNH0"

	want := requireEqualPage(t, reusing, rebuilding, options, staleCursor)
	if !want.Restart {
		t.Fatal("the stale cursor did not restart the paging")
	}

	const callers = 16

	pages := make([]conversation.ReorientPage, callers)
	failures := make([]error, callers)

	var group sync.WaitGroup

	for i := range callers {
		group.Go(func() {
			pages[i], failures[i] = reusing.ReorientPage(
				t.Context(),
				options,
				staleCursor,
				reusePageBytes,
			)
		})
	}

	group.Wait()

	for i := range callers {
		if failures[i] != nil || !reflect.DeepEqual(pages[i], want) {
			t.Fatalf("page %d = %+v, %v, want %+v", i, pages[i], failures[i], want)
		}
	}
}

// BenchmarkReorientPage requests the second page of a large transcript.
func BenchmarkReorientPage(b *testing.B) {
	content, _ := largeTranscript()
	reusing, rebuilding, _, _ := newReuseIndexes(b, content)
	options := conversation.ReorientOptions{ConversationID: "claude:s", SyntheticPreCompact: true}

	for name, index := range map[string]*conversation.Index{
		"rebuilding": rebuilding,
		"reusing":    reusing,
	} {
		first, err := index.ReorientPage(b.Context(), options, "", 0)
		if err != nil {
			b.Fatal(err)
		}

		b.Run(
			name,
			func(b *testing.B) {
				b.ReportAllocs()

				for b.Loop() {
					if _, err := index.ReorientPage(
						b.Context(),
						options,
						first.NextCursor,
						0,
					); err != nil {
						b.Fatal(err)
					}
				}
			},
		)
	}
}
