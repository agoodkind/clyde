package clispec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/v2/mcp"
	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/cli/output"
	conv "goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/sandbox"
	"goodkind.io/clyde/internal/tokencount"
	"goodkind.io/gklog/correlation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNameSpellings(t *testing.T) {
	t.Parallel()
	name := Name{Canonical: "get_conversation"}
	if got := name.CLI(); got != "get-conversation" {
		t.Errorf("CLI(): got %q, want %q", got, "get-conversation")
	}

	if got := name.MCP(); got != "clyde_get_conversation" {
		t.Errorf("MCP(): got %q, want %q", got, "clyde_get_conversation")
	}
}

func TestCLISinkWriteFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "out.txt")
	sink := NewCLISink(&bytes.Buffer{})
	if err := sink.WriteFile(path, []byte("body")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	if string(got) != "body" {
		t.Errorf("file body: got %q, want %q", got, "body")
	}
}

func TestMCPSinkCollects(t *testing.T) {
	t.Parallel()
	sink := &MCPSink{}
	_ = sink.Text("a")
	_ = sink.Bytes([]byte("b"))
	_ = sink.RawBytes([]byte("c"))
	_ = sink.WriteFile("ignored", []byte("d"))
	if got := sink.String(); got != "abcd" {
		t.Errorf("String(): got %q, want %q", got, "abcd")
	}

	if sink.Surface() != SurfaceMCP {
		t.Errorf("Surface(): got %d, want SurfaceMCP", sink.Surface())
	}
}

// probeInput exercises every parameter kind plus a positional argument.
type probeInput struct {
	ID      string
	Count   int
	On      bool
	Mode    string
	Surface Surface
}

type probePayload struct {
	ID    string `json:"id"`
	Count int    `json:"count"`
	On    bool   `json:"on"`
	Mode  string `json:"mode"`
}

func (probeInput) isClispecInput()               {}
func (probeInput) isClispecPrepared()            {}
func (probePayload) isClispecStructuredPayload() {}

type stringListProbeInput struct {
	Items []string
}

type stringListProbePayload struct {
	Items []string `json:"items"`
}

func (stringListProbeInput) isClispecInput()               {}
func (stringListProbeInput) isClispecPrepared()            {}
func (stringListProbePayload) isClispecStructuredPayload() {}

// probeOp uses P = probeInput with an identity Prepare: the test exercises the
// binding and rendering machinery, not input validation, so the prepared payload
// is the bound input unchanged.
func probeOp() Operation[probeInput, probeInput] {
	return Operation[probeInput, probeInput]{
		Name:       Name{Canonical: "probe_op"},
		Surfaces:   SurfaceSet{CLI: true, MCP: true},
		outputKind: resultKindValue,
		Short:      "probe",
		Args: []Arg[probeInput]{
			PositionalArg("the_id", "id", func(in *probeInput, v string) { in.ID = v }),
		},
		Params: []Param[probeInput]{
			IntParam("count", "count", 7, func(in *probeInput, v int) { in.Count = v }),
			BoolParam("on", "on", false, func(in *probeInput, v bool) { in.On = v }),
			EnumParam(
				"mode",
				"mode",
				"alpha",
				[]string{"alpha", "beta"},
				func(in *probeInput, v string) { in.Mode = v },
			),
		},
		New: func() probeInput {
			return probeInput{
				ID:      "",
				Count:   7,
				On:      false,
				Mode:    "alpha",
				Surface: SurfaceCLI,
			}
		},
		Children: nil,
		Prepare:  func(in probeInput) (probeInput, error) { return in, nil },
		Run:      nil,
		runResult: func(_ context.Context, in probeInput) (Result, error) {
			payload := probePayload{ID: in.ID, Count: in.Count, On: in.On, Mode: in.Mode}
			return valueResult{Payload: payload, Text: formatProbe(payload)}, nil
		},
	}
}

func stringListProbeOp() Operation[stringListProbeInput, stringListProbeInput] {
	return Operation[stringListProbeInput, stringListProbeInput]{
		Name:       Name{Canonical: "string_list_probe"},
		Surfaces:   SurfaceSet{CLI: true, MCP: true},
		outputKind: resultKindValue,
		Short:      "string-list probe",
		Args:       nil,
		Params: []Param[stringListProbeInput]{
			StringSliceParam(
				"items",
				"items",
				nil,
				func(in *stringListProbeInput, v []string) {
					in.Items = append([]string(nil), v...)
				},
			),
		},
		New:      func() stringListProbeInput { return stringListProbeInput{Items: nil} },
		Children: nil,
		Prepare:  func(in stringListProbeInput) (stringListProbeInput, error) { return in, nil },
		Run:      nil,
		runResult: func(_ context.Context, in stringListProbeInput) (Result, error) {
			return valueResult{
				Payload: stringListProbePayload{Items: append([]string(nil), in.Items...)},
				Text:    strings.Join(in.Items, ","),
			}, nil
		},
	}
}

func formatProbe(in probePayload) string {
	onText := "off"
	if in.On {
		onText = "on"
	}

	return in.ID + ":" + itoa(in.Count) + ":" + onText + ":" + in.Mode
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}

	neg := n < 0
	if neg {
		n = -n
	}

	var digits []byte

	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}

	if neg {
		return "-" + string(digits)
	}

	return string(digits)
}

func testFactory(out *bytes.Buffer) *cli.Factory {
	return &cli.Factory{
		IOStreams: &cli.IOStreams{In: &bytes.Buffer{}, Out: out, Err: &bytes.Buffer{}},
	}
}

func rootWithChild(child *cobra.Command) *cobra.Command {
	root := &cobra.Command{Use: "root"}
	output.PersistentFlag(root)
	root.AddCommand(child)

	return root
}

func TestCobraRenderBindsAllKinds(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	root := rootWithChild(probeOp().cobraCommand(testFactory(&out)))
	root.SetArgs([]string{"probe-op", "abc", "--count", "12", "--on", "--mode", "beta"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	if got := out.String(); got != "abc:12:on:beta" {
		t.Errorf("cli output: got %q, want %q", got, "abc:12:on:beta")
	}
}

func TestCobraRenderUsesDefaults(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	root := rootWithChild(probeOp().cobraCommand(testFactory(&out)))
	root.SetArgs([]string{"probe-op", "abc"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	if got := out.String(); got != "abc:7:off:alpha" {
		t.Errorf("cli output: got %q, want %q", got, "abc:7:off:alpha")
	}
}

func TestCobraRenderBindsStringSliceParam(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	root := rootWithChild(stringListProbeOp().cobraCommand(testFactory(&out)))
	root.SetArgs([]string{"string-list-probe", "--items", "alpha,beta", "--items", "gamma"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	if got := out.String(); got != "alpha,beta,gamma" {
		t.Fatalf("string list cli output: got %q, want %q", got, "alpha,beta,gamma")
	}
}

func TestCobraRenderJSONUsesStructuredPayload(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	root := rootWithChild(probeOp().cobraCommand(testFactory(&out)))
	root.SetArgs([]string{"--output-format", "json", "probe-op", "abc"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	var got map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal output: %v\n%s", err, out.String())
	}

	if _, ok := got["_meta"]; !ok {
		t.Fatalf("json output missing _meta: %s", out.String())
	}
}

type artifactProbePayload struct {
	Text string `json:"text"`
}

func (artifactProbePayload) isClispecStructuredPayload() {}

func artifactProbeOp() Operation[probeInput, probeInput] {
	return Operation[probeInput, probeInput]{
		Name:       Name{Canonical: "artifact_probe"},
		Surfaces:   SurfaceSet{CLI: true, MCP: true},
		outputKind: resultKindArtifact,
		Short:      "artifact probe",
		Args:       nil,
		Params:     nil,
		New:        func() probeInput { return probeInput{} },
		Children:   nil,
		Prepare:    func(in probeInput) (probeInput, error) { return in, nil },
		Run:        nil,
		runResult: func(_ context.Context, _ probeInput) (Result, error) {
			return artifactResult{
				Payload:     artifactProbePayload{Text: "json-text"},
				Body:        []byte("body"),
				DefaultPath: "",
				Pipe:        false,
				Text:        "human-text",
				InlineText:  "inline-text",
			}, nil
		},
	}
}

func TestCobraRenderJSONUsesStructuredPayloadForInlineArtifact(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	root := rootWithChild(artifactProbeOp().cobraCommand(testFactory(&out)))
	root.SetArgs([]string{"--output-format", "json", "artifact-probe"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	var got map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal output: %v\n%s", err, out.String())
	}

	if _, ok := got["_meta"]; !ok {
		t.Fatalf("json output missing _meta: %s", out.String())
	}
}

func sizeStats(lines, chars int, size string) string {
	return fmt.Sprintf("  lines: %d\n  chars: %d\n  size:  %s\n", lines, chars, size)
}

func TestStatsLinesCountsBody(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "two ascii lines", body: "alpha\nbeta\n", want: sizeStats(2, 11, "11 B")},
		{name: "one line no newline", body: "value text", want: sizeStats(1, 10, "10 B")},
		{name: "empty", body: "", want: sizeStats(0, 0, "0 B")},
		{name: "unicode runes differ from bytes", body: "é\n", want: sizeStats(1, 2, "3 B")},
		{
			name: "kibibyte groups digits",
			body: strings.Repeat("x", 1024),
			want: "  lines: 1\n  chars: 1,024\n  size:  1.0 KB\n",
		},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				if got := statsLines([]byte(tc.body), bodyStats{}); got != tc.want {
					t.Fatalf("statsLines() = %q, want %q", got, tc.want)
				}
			},
		)
	}
}

func TestWroteConfirmation(t *testing.T) {
	t.Parallel()
	got := wroteConfirmation("/tmp/out.md", []byte("alpha\nbeta\n"), bodyStats{})
	want := "wrote: /tmp/out.md\n" + sizeStats(2, 11, "11 B")
	if got != want {
		t.Fatalf("wroteConfirmation() = %q, want %q", got, want)
	}
}

func TestWroteConfirmationListsEveryStat(t *testing.T) {
	t.Parallel()
	stats := bodyStats{
		exact:    &tokencount.Estimate{Tokenizer: "anthropic count_tokens", Tokens: 40},
		estimate: tokencount.Estimate{Tokenizer: "o200k x 1.3", Tokens: 42},
		model:    "claude-opus-5-5",
		requested: []statPair{
			{label: "max_tokens", value: "500k"},
			{label: "only", value: "chat, tool_outputs"},
		},
		truncated: true,
		original:  &daemon.ExportSize{Lines: 5, Chars: 30, Bytes: 2048, Tokens: 100},
	}
	got := wroteConfirmation("/tmp/out.md", []byte("alpha\nbeta\n"), stats)
	want := `wrote: /tmp/out.md
  model: claude-opus-5-5

  requested
    max_tokens: 500k
    only:       chat, tool_outputs

  original
    lines:  5
    chars:  30
    size:   2.0 KB
    tokens: 100 (anthropic count_tokens)

  trimmed
    lines:  -3
    chars:  -19
    size:   -2.0 KB
    tokens: -60 (anthropic count_tokens)

  final
    lines:    2
    chars:    11
    size:     11 B
    tokens:   40 (anthropic count_tokens)
    estimate: 42 (o200k x 1.3)
`
	if got != want {
		t.Fatalf("wroteConfirmation() = %q, want %q", got, want)
	}
}

func TestCopyConfirmationIncludesEstimate(t *testing.T) {
	t.Parallel()
	stats := bodyStats{estimate: tokencount.Estimate{Tokenizer: "o200k", Tokens: 7}}
	got := copyConfirmation([]byte("alpha\nbeta\n"), stats)
	want := "copied to clipboard\n  lines:    2\n  chars:    11\n  size:     11 B\n  estimate: 7 (o200k)\n"
	if got != want {
		t.Fatalf("copyConfirmation() = %q, want %q", got, want)
	}
}

// TestRenderCopyResultCopiesArtifactBody asserts --copy is additive: the normal
// output still renders to stdout, the artifact body is copied, and the size
// confirmation lands on stderr, not stdout.
func TestRenderCopyResultCopiesArtifactBody(t *testing.T) {
	body := []byte("alpha\nbeta\n")
	var copied []byte
	originalClipboardCopy := clipboardCopy
	clipboardCopy = func(_ context.Context, got []byte) error {
		copied = append([]byte(nil), got...)
		return nil
	}
	t.Cleanup(func() { clipboardCopy = originalClipboardCopy })

	var out, errOut bytes.Buffer
	result := artifactResult{
		Payload:     artifactProbePayload{Text: "json-text"},
		Body:        body,
		DefaultPath: "",
		Pipe:        false,
		Text:        "human-text",
		InlineText:  "inline-text",
	}

	err := renderCLIResult(
		withCopy(context.Background(), true),
		&out,
		&errOut,
		output.FormatText,
		resultKindArtifact,
		result,
	)
	if err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	if !bytes.Equal(copied, body) {
		t.Fatalf("copied body = %q, want %q", string(copied), string(body))
	}

	if got := out.String(); got != "human-text" {
		t.Fatalf("normal output = %q, want %q", got, "human-text")
	}

	if got := errOut.String(); got != "copied to clipboard\n"+sizeStats(2, 11, "11 B") {
		t.Fatalf(
			"copy confirmation = %q, want %q",
			got,
			"copied to clipboard\n"+sizeStats(2, 11, "11 B"),
		)
	}
}

// TestRenderJSONResultWritesNoHeaderToErrOut asserts JSON output keeps its
// metadata inside the document as _meta and does not also emit the text
// trace-id header on stderr, so JSON behavior is unchanged.
func TestRenderJSONResultWritesNoHeaderToErrOut(t *testing.T) {
	t.Parallel()
	ctx := correlation.WithContext(
		context.Background(),
		correlation.Context{
			TraceID: correlation.TraceID("11111111111111111111111111111111"),
			SpanID:  correlation.SpanID("2222222222222222"),
		},
	)
	var out, errOut bytes.Buffer
	result := valueResult{
		Payload: probePayload{ID: "json", Count: 1, On: false, Mode: "alpha"},
		Text:    "value text",
	}
	if err := renderCLIResult(
		ctx,
		&out,
		&errOut,
		output.FormatJSON,
		resultKindValue,
		result,
	); err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	if got := errOut.String(); got != "" {
		t.Fatalf(
			"stderr = %q, want empty (JSON keeps _meta in the document, no stderr header)",
			got,
		)
	}

	if !strings.Contains(out.String(), "_meta") {
		t.Fatalf("stdout = %q, want JSON containing _meta", out.String())
	}
}

func TestRenderCopyOnlyArtifactWritesNoFile(t *testing.T) {
	var copied []byte
	originalClipboardCopy := clipboardCopy
	clipboardCopy = func(_ context.Context, got []byte) error {
		copied = append([]byte(nil), got...)
		return nil
	}
	t.Cleanup(func() { clipboardCopy = originalClipboardCopy })

	var out, errOut bytes.Buffer
	result := artifactResult{
		Payload:     artifactProbePayload{Text: "json-text"},
		Body:        []byte("a\nb\n"),
		DefaultPath: "",
		Pipe:        false,
		Text:        "",
		InlineText:  "",
	}

	err := renderCLIResult(
		withCopy(context.Background(), true),
		&out,
		&errOut,
		output.FormatText,
		resultKindArtifact,
		result,
	)
	if err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	if got := out.String(); got != "" {
		t.Fatalf("stdout = %q, want empty", got)
	}

	if !bytes.Equal(copied, []byte("a\nb\n")) {
		t.Fatalf("copied body = %q, want %q", string(copied), "a\nb\n")
	}

	if got := errOut.String(); got != "copied to clipboard\n"+sizeStats(2, 4, "4 B") {
		t.Fatalf(
			"copy confirmation = %q, want %q",
			got,
			"copied to clipboard\n"+sizeStats(2, 4, "4 B"),
		)
	}
}

// TestRenderCopyResultCopiesValueText asserts the value text is copied and the
// singular "line" form is used for a one-line body.
func TestRenderCopyResultCopiesValueText(t *testing.T) {
	var copied []byte
	originalClipboardCopy := clipboardCopy
	clipboardCopy = func(_ context.Context, got []byte) error {
		copied = append([]byte(nil), got...)
		return nil
	}
	t.Cleanup(func() { clipboardCopy = originalClipboardCopy })

	var out, errOut bytes.Buffer
	result := valueResult{
		Payload: probePayload{ID: "copy", Count: 2, On: false, Mode: "alpha"},
		Text:    "value text",
	}

	err := renderCLIResult(
		withCopy(context.Background(), true),
		&out,
		&errOut,
		output.FormatText,
		resultKindValue,
		result,
	)
	if err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	if got := string(copied); got != "value text" {
		t.Fatalf("copied value = %q, want %q", got, "value text")
	}

	if got := out.String(); got != "value text" {
		t.Fatalf("normal output = %q, want %q", got, "value text")
	}

	if got := errOut.String(); got != "copied to clipboard\n"+sizeStats(1, 10, "10 B") {
		t.Fatalf(
			"copy confirmation = %q, want %q",
			got,
			"copied to clipboard\n"+sizeStats(1, 10, "10 B"),
		)
	}
}

// TestRenderCopyResultJSONCopiesJSON asserts --format json copies the JSON
// document a reader would see, not the plain text body, and that the copied
// bytes match what the terminal rendered.
func TestRenderCopyResultJSONCopiesJSON(t *testing.T) {
	var copied []byte
	originalClipboardCopy := clipboardCopy
	clipboardCopy = func(_ context.Context, got []byte) error {
		copied = append([]byte(nil), got...)
		return nil
	}
	t.Cleanup(func() { clipboardCopy = originalClipboardCopy })

	var out, errOut bytes.Buffer
	result := valueResult{
		Payload: probePayload{ID: "copy", Count: 2, On: true, Mode: "beta"},
		Text:    "value text",
	}

	err := renderCLIResult(
		withCopy(context.Background(), true),
		&out,
		&errOut,
		output.FormatJSON,
		resultKindValue,
		result,
	)
	if err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	var copiedDoc map[string]json.RawMessage
	if err := json.Unmarshal(copied, &copiedDoc); err != nil {
		t.Fatalf("copied bytes are not JSON: %v\n%s", err, string(copied))
	}

	if string(copied) == "value text" {
		t.Fatal("copied the text body, want the JSON document")
	}

	if got := out.String(); got != string(copied) {
		t.Fatalf("copied JSON %q does not match rendered stdout %q", string(copied), got)
	}

	wantConfirm := copyConfirmation(copied, bodyStats{})
	if got := errOut.String(); got != wantConfirm {
		t.Fatalf("copy confirmation = %q, want %q", got, wantConfirm)
	}
}

// TestRenderCopyResultAdditiveWithStdout asserts copy and --stdout do both: the
// raw body streams to stdout uncorrupted, the body is copied, and the
// confirmation is isolated on stderr.
func TestRenderCopyResultAdditiveWithStdout(t *testing.T) {
	body := []byte("line1\nline2\nline3\n")
	var copied []byte
	originalClipboardCopy := clipboardCopy
	clipboardCopy = func(_ context.Context, got []byte) error {
		copied = append([]byte(nil), got...)
		return nil
	}
	t.Cleanup(func() { clipboardCopy = originalClipboardCopy })

	var out, errOut bytes.Buffer
	result := artifactResult{
		Payload:     artifactProbePayload{Text: "json-text"},
		Body:        body,
		DefaultPath: "",
		Pipe:        true,
		Text:        "",
		InlineText:  string(body),
	}

	err := renderCLIResult(
		withCopy(context.Background(), true),
		&out,
		&errOut,
		output.FormatText,
		resultKindArtifact,
		result,
	)
	if err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	if got := out.String(); got != string(body) {
		t.Fatalf("stdout = %q, want raw body %q", got, string(body))
	}

	if !bytes.Equal(copied, body) {
		t.Fatalf("copied body = %q, want %q", string(copied), string(body))
	}

	want := "copied to clipboard\n" + sizeStats(3, 18, "18 B")
	if got := errOut.String(); got != want {
		t.Fatalf("copy confirmation = %q, want %q", got, want)
	}
}

// TestRenderCopyResultSurfacesClipboardError asserts a clipboard failure (as on
// non-macOS platforms) surfaces as an error after the body was written, with no
// false "copied" confirmation.
func TestRenderCopyResultSurfacesClipboardError(t *testing.T) {
	originalClipboardCopy := clipboardCopy
	clipboardCopy = func(_ context.Context, _ []byte) error {
		return errors.New("clipboard copy is not supported on this platform")
	}
	t.Cleanup(func() { clipboardCopy = originalClipboardCopy })

	var out, errOut bytes.Buffer
	result := artifactResult{
		Payload:     artifactProbePayload{Text: "json-text"},
		Body:        []byte("data\n"),
		DefaultPath: "",
		Pipe:        true,
		Text:        "",
		InlineText:  "data\n",
	}

	err := renderCLIResult(
		withCopy(context.Background(), true),
		&out,
		&errOut,
		output.FormatText,
		resultKindArtifact,
		result,
	)
	if err == nil {
		t.Fatal("expected clipboard error to surface")
	}

	if got := out.String(); got != "data\n" {
		t.Fatalf("stdout = %q, want body written before copy failure", got)
	}

	if got := errOut.String(); got != "" {
		t.Fatalf("no confirmation should print on copy failure, got %q", got)
	}
}

func TestRenderCopyResultIncludesTokenizer(t *testing.T) {
	body := []byte("alpha\nbeta\n")
	spec := &tokencount.Spec{Family: tokencount.FamilyGPT}
	wantEstimate := spec.Count(string(body))
	var copied []byte
	originalClipboardCopy := clipboardCopy
	clipboardCopy = func(_ context.Context, got []byte) error {
		copied = append([]byte(nil), got...)
		return nil
	}
	t.Cleanup(func() { clipboardCopy = originalClipboardCopy })

	var out, errOut bytes.Buffer
	result := artifactResult{
		Payload:     artifactProbePayload{Text: "json-text"},
		Body:        body,
		DefaultPath: "",
		Pipe:        false,
		Text:        "human-text",
		InlineText:  "inline-text",
		Tokens:      spec,
	}
	if err := renderCLIResult(
		withCopy(context.Background(), true),
		&out,
		&errOut,
		output.FormatText,
		resultKindArtifact,
		result,
	); err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	if !bytes.Equal(copied, body) {
		t.Fatalf("copied body = %q, want %q", string(copied), string(body))
	}

	want := copyConfirmation(body, bodyStats{estimate: wantEstimate})
	if got := errOut.String(); got != want {
		t.Fatalf("copy confirmation = %q, want %q", got, want)
	}
}

func TestRenderCopyJSONRecountsCopiedBytes(t *testing.T) {
	body := []byte("alpha\nbeta\n")
	spec := &tokencount.Spec{Family: tokencount.FamilyGPT}
	var copied []byte
	originalClipboardCopy := clipboardCopy
	clipboardCopy = func(_ context.Context, got []byte) error {
		copied = append([]byte(nil), got...)
		return nil
	}
	t.Cleanup(func() { clipboardCopy = originalClipboardCopy })

	var out, errOut bytes.Buffer
	result := artifactResult{
		Payload: exportTranscriptOutput{
			ConversationID: "claude:probe",
			Format:         "markdown",
			Bytes:          len(body),
		},
		Body:       body,
		InlineText: string(body),
		Tokens:     spec,
	}
	if err := renderCLIResult(
		withCopy(context.Background(), true),
		&out,
		&errOut,
		output.FormatJSON,
		resultKindArtifact,
		result,
	); err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	if bytes.Equal(copied, body) {
		t.Fatal("copied the transcript body, want the JSON document")
	}

	want := copyConfirmation(copied, bodyStats{estimate: spec.Count(string(copied))})
	if got := errOut.String(); got != want {
		t.Fatalf("copy confirmation = %q, want %q", got, want)
	}

	transcriptWant := copyConfirmation(body, bodyStats{estimate: spec.Count(string(body))})
	if errOut.String() == transcriptWant {
		t.Fatal("copy confirmation used transcript tokens, want JSON document tokens")
	}
}

func TestRenderCLIArtifactWriteIncludesSize(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "out.md")
	body := []byte("alpha\nbeta\n")
	var out, errOut bytes.Buffer
	result := artifactResult{
		Payload:     artifactProbePayload{Text: "json-text"},
		Body:        body,
		DefaultPath: path,
		Pipe:        false,
		Text:        wroteConfirmation(path, body, bodyStats{}),
		InlineText:  string(body),
	}
	if err := renderCLIResult(
		context.Background(),
		&out,
		&errOut,
		output.FormatText,
		resultKindArtifact,
		result,
	); err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	gotBody, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read export file: %v", err)
	}

	if !bytes.Equal(gotBody, body) {
		t.Fatalf("export file body = %q, want %q", string(gotBody), string(body))
	}

	want := "wrote: " + path + "\n" + sizeStats(2, 11, "11 B")
	if got := out.String(); got != want {
		t.Fatalf("write confirmation = %q, want %q", got, want)
	}
}

func TestCobraRejectsUnknownEnum(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	root := rootWithChild(probeOp().cobraCommand(testFactory(&out)))
	root.SetArgs([]string{"probe-op", "abc", "--mode", "gamma"})
	root.SilenceErrors = true
	root.SilenceUsage = true
	if err := root.Execute(); err == nil {
		t.Fatal("expected error for unknown enum value, got nil")
	}
}

func TestMitmBaselineSeedCommandRejectsMissingUpstream(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	root := rootWithChild(mitmBaselineSeedOp().cobraCommand(testFactory(&out)))
	root.SetArgs([]string{"seed"})
	root.SilenceErrors = true
	if err := root.Execute(); err == nil {
		t.Fatal("expected error for missing upstream")
	} else if !strings.Contains(err.Error(), "upstream is required") {
		t.Fatalf(
			"missing upstream error = %q, want substring %q",
			err.Error(),
			"upstream is required",
		)
	}
}

func TestMCPHandlerBindsAndIsLenient(t *testing.T) {
	t.Parallel()
	_, handler := probeOp().mcpTool()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"the_id": "xyz",
		"count":  float64(3),
		"on":     true,
		"mode":   "unknown_falls_back",
	}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}

	text := textOf(t, result)
	if text != "xyz:3:on:alpha" {
		t.Errorf("mcp output: got %q, want %q", text, "xyz:3:on:alpha")
	}
}

func TestMCPHandlerStructuredContent(t *testing.T) {
	t.Parallel()
	_, handler := probeOp().mcpTool()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"the_id": "xyz"}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}

	if result.StructuredContent == nil {
		t.Fatal("structured content missing")
	}

	raw, ok := result.StructuredContent.(json.RawMessage)
	if !ok {
		t.Fatalf("structured content type = %T, want json.RawMessage", result.StructuredContent)
	}

	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal structured content: %v\n%s", err, string(raw))
	}

	if _, ok := got["_meta"]; !ok {
		t.Fatalf("structured content missing _meta: %s", string(raw))
	}
}

func TestSearchStructuredSurfacesLabelSemanticFreshness(t *testing.T) {
	t.Parallel()
	payload := searchConversationsOutputFromDomain(conv.SearchConversationsResult{
		Freshness: conv.SearchFreshness{
			Manifest:     7,
			Needed:       2,
			Embedded:     5,
			Pending:      2,
			LastSyncUnix: 123,
		},
	})
	result := valueResult{Payload: payload, Text: "search result"}

	var terminal bytes.Buffer
	if err := renderCLIResult(
		context.Background(),
		&terminal,
		&bytes.Buffer{},
		output.FormatJSON,
		resultKindValue,
		result,
	); err != nil {
		t.Fatal(err)
	}

	assertSemanticFreshnessField(t, terminal.Bytes(), "terminal")

	mcpResult, err := renderMCPResult(context.Background(), resultKindValue, result)
	if err != nil {
		t.Fatal(err)
	}

	raw, ok := mcpResult.StructuredContent.(json.RawMessage)
	if !ok {
		t.Fatalf(
			"MCP structured content type = %T, want json.RawMessage",
			mcpResult.StructuredContent,
		)
	}

	assertSemanticFreshnessField(t, raw, "MCP")
}

func assertSemanticFreshnessField(t *testing.T, body []byte, surface string) {
	t.Helper()
	if !bytes.Contains(body, []byte(`"semantic_freshness":{"manifest":7`)) {
		t.Fatalf("%s output missing semantic freshness: %s", surface, body)
	}

	if bytes.Contains(body, []byte(`"freshness":`)) {
		t.Fatalf("%s output retained generic freshness: %s", surface, body)
	}
}

func TestSearchMCPHandlerMarksEngineRefusalAsToolError(t *testing.T) {
	t.Parallel()
	operation := searchOp()
	operation.runResult = func(_ context.Context, _ searchPayload) (Result, error) {
		cause := status.Error(
			codes.InvalidArgument,
			"conversation_search_source_refused: conversation search source refused the query",
		)

		return nil, fmt.Errorf("search conversations: daemon rpc: %w", cause)
	}
	_, handler := operation.mcpTool()
	ctx := correlation.WithContext(
		context.Background(),
		correlation.Context{
			TraceID: correlation.TraceID("11111111111111111111111111111111"),
			SpanID:  correlation.SpanID("2222222222222222"),
		},
	)
	request := mcp.CallToolRequest{}
	request.Params.Arguments = map[string]any{"query": "oversized input"}

	result, err := handler(ctx, request)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}

	if !result.IsError {
		t.Fatal("IsError = false, want true")
	}

	text := textOf(t, result)

	for _, expected := range []string{
		"conversation_search_source_refused",
		"conversation search source refused the query",
	} {
		if !strings.Contains(text, expected) {
			t.Fatalf("tool error missing %q: %q", expected, text)
		}
	}

	for _, forbidden := range []string{
		"rpc error:",
		"code = ",
		"desc = ",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("tool error leaked raw gRPC syntax %q: %q", forbidden, text)
		}
	}

	if result.StructuredContent != nil {
		t.Fatalf("structured content = %T, want nil on a refusal", result.StructuredContent)
	}

	if strings.Contains(text, `"matches"`) || strings.Contains(text, "No results found") {
		t.Fatalf("tool error contains an empty-result payload: %q", text)
	}
}

func TestMCPHandlerMarksResultRenderingFailureAsToolError(t *testing.T) {
	t.Parallel()
	operation := probeOp()
	operation.outputKind = resultKindArtifact
	_, handler := operation.mcpTool()
	request := mcp.CallToolRequest{}
	request.Params.Arguments = map[string]any{"the_id": "xyz"}
	ctx := correlation.WithContext(
		context.Background(),
		correlation.Context{
			TraceID: correlation.TraceID("33333333333333333333333333333333"),
			SpanID:  correlation.SpanID("4444444444444444"),
		},
	)

	result, err := handler(ctx, request)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}

	if !result.IsError {
		t.Fatal("IsError = false, want true")
	}

	text := textOf(t, result)

	for _, expected := range []string{
		"declared artifact output but returned value",
	} {
		if !strings.Contains(text, expected) {
			t.Fatalf("tool error missing %q: %q", expected, text)
		}
	}
}

func TestRenderMCPArtifactWritesFileAndPreservesResult(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "claude-probe.txt")
	body := []byte("export body\n")
	result, err := renderMCPResult(
		context.Background(),
		resultKindArtifact,
		artifactResult{
			Payload: exportTranscriptOutput{
				ConversationID: "claude:probe",
				Format:         "plain_text",
				Path:           path,
				Bytes:          len(body),
			},
			Body:        body,
			DefaultPath: path,
			Text:        "wrote: " + path + "\n",
			InlineText:  string(body),
		},
	)
	if err != nil {
		t.Fatalf("renderMCPResult: %v", err)
	}

	gotBody, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read export file: %v", err)
	}

	if !bytes.Equal(gotBody, body) {
		t.Fatalf("export file body = %q, want %q", string(gotBody), string(body))
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat export file: %v", err)
	}

	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("export file permissions = %o, want 600", got)
	}

	if got := textOf(t, result); got != "wrote: "+path+"\n" {
		t.Fatalf(
			"mcp text after file write does not match receipt; got text and path: %q, %q",
			got,
			path,
		)
	}

	raw, ok := result.StructuredContent.(json.RawMessage)
	if !ok {
		t.Fatalf("structured content type = %T, want json.RawMessage", result.StructuredContent)
	}

	var got exportTranscriptOutput
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal structured content: %v\n%s", err, string(raw))
	}

	if got.ConversationID != "claude:probe" || got.Format != "plain_text" || got.Path != path ||
		got.Bytes != len(body) {
		t.Fatalf("structured export = %#v, want preserved export metadata", got)
	}

	replacement := []byte("replacement export body\n")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("make export file permissive: %v", err)
	}

	_, err = renderMCPResult(
		context.Background(),
		resultKindArtifact,
		artifactResult{
			Payload: exportTranscriptOutput{
				ConversationID: "claude:probe",
				Format:         "plain_text",
				Path:           path,
				Bytes:          len(replacement),
			},
			Body:        replacement,
			DefaultPath: path,
			InlineText:  string(replacement),
		},
	)
	if err != nil {
		t.Fatalf("render replacement MCP result: %v", err)
	}

	gotBody, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read replacement export file: %v", err)
	}

	if !bytes.Equal(gotBody, replacement) {
		t.Fatalf("replacement export file body = %q, want %q", string(gotBody), string(replacement))
	}

	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("stat replacement export file: %v", err)
	}

	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("replacement export file permissions = %o, want 600", got)
	}
}

func TestRenderMCPArtifactReturnsWriteFailure(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing", "export.txt")
	_, err := renderMCPResult(
		context.Background(),
		resultKindArtifact,
		artifactResult{
			Payload:     artifactProbePayload{Text: "metadata"},
			Body:        []byte("body"),
			DefaultPath: path,
			InlineText:  "body",
		},
	)
	if err == nil {
		t.Fatal("renderMCPResult succeeded when the artifact file could not be written")
	}

	if !strings.Contains(err.Error(), path) {
		t.Fatalf("write error = %q, want path %q", err, path)
	}
}

func TestMCPHandlerRequiresPositional(t *testing.T) {
	t.Parallel()
	_, handler := probeOp().mcpTool()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}

	if got := textOf(t, result); got != "the_id is required" {
		t.Errorf("missing positional: got %q, want %q", got, "the_id is required")
	}
}

func TestMCPHandlerBindsStringSliceParam(t *testing.T) {
	t.Parallel()
	_, handler := stringListProbeOp().mcpTool()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"items": []any{"alpha", "beta"}}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}

	if got := textOf(t, result); got != "alpha,beta" {
		t.Fatalf("string list mcp output: got %q, want %q", got, "alpha,beta")
	}
}

func taskOnlyProbeOp() Operation[probeInput, probeInput] {
	return Operation[probeInput, probeInput]{
		Name:           Name{Canonical: "task_only_probe"},
		Surfaces:       SurfaceSet{CLI: false, MCP: true},
		outputKind:     resultKindValue,
		Short:          "task-only probe",
		Args:           nil,
		Params:         nil,
		New:            func() probeInput { return probeInput{} },
		Children:       nil,
		Prepare:        func(in probeInput) (probeInput, error) { return in, nil },
		Run:            nil,
		runResult:      nil,
		MCPTaskSupport: mcp.TaskSupportOptional,
		MCPTaskRun:     nil,
		mcpTaskResult: func(_ context.Context, _ probeInput) (Result, error) {
			return valueResult{
				Payload: probePayload{ID: "task", Count: 1, On: false, Mode: "alpha"},
				Text:    "task-only",
			}, nil
		},
	}
}

func TestMCPResultHandlerRejectsTaskOnlyOperationWithoutTask(t *testing.T) {
	t.Parallel()
	_, handler := taskOnlyProbeOp().mcpTool()
	result, err := handler(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}

	if !result.IsError {
		t.Fatal("IsError = false, want true")
	}

	if got := textOf(t, result); got != "task_only_probe requires task-augmented MCP calls" {
		t.Fatalf(
			"task-only error: got %q, want %q",
			got,
			"task_only_probe requires task-augmented MCP calls",
		)
	}
}

func TestDefaultExportOutputPath(t *testing.T) {
	t.Parallel()
	got := defaultExportOutputPath("claude:1a2b/3c", "json")
	if got != "claude-1a2b-3c.json" {
		t.Fatalf("defaultExportOutputPath() = %q, want %q", got, "claude-1a2b-3c.json")
	}
}

func TestExportDestinationPath(t *testing.T) {
	t.Parallel()
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}

	defaultPath := defaultExportOutputPath("claude:probe", conv.ExportFormatMarkdown)

	cases := []struct {
		name       string
		outputPath string
		stdout     bool
		copy       bool
		want       string
	}{
		{
			name:       "implicit file",
			outputPath: "",
			stdout:     false,
			copy:       false,
			want:       filepath.Join(workingDirectory, defaultPath),
		},
		{
			name:       "explicit file",
			outputPath: "transcript.md",
			stdout:     false,
			copy:       false,
			want:       filepath.Join(workingDirectory, "transcript.md"),
		},
		{
			name:       "explicit file with copy",
			outputPath: "transcript.md",
			stdout:     false,
			copy:       true,
			want:       filepath.Join(workingDirectory, "transcript.md"),
		},
		{name: "stdout", outputPath: "", stdout: true, copy: false, want: ""},
		{name: "copy only", outputPath: "", stdout: false, copy: true, want: ""},
		{name: "stdout with copy", outputPath: "", stdout: true, copy: true, want: ""},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				if tc.copy {
					ctx = withCopy(ctx, true)
				}

				payload := exportPayload{
					ConversationID: "claude:probe",
					Options: conv.ExportOptions{
						Format: conv.ExportFormatMarkdown,
					},
					OutputPath: tc.outputPath,
					Stdout:     tc.stdout,
				}
				got, err := exportDestinationPath(ctx, payload)
				if err != nil {
					t.Fatalf("exportDestinationPath: %v", err)
				}

				if got != tc.want {
					t.Fatalf("exportDestinationPath() = %q, want %q", got, tc.want)
				}
			},
		)
	}
}

func TestExportDestinationPathReturnsInlineForMCP(t *testing.T) {
	t.Parallel()
	ctx := withSurface(context.Background(), SurfaceMCP)
	path, err := exportDestinationPath(
		ctx,
		exportPayload{
			ConversationID: "claude:probe",
			Options: conv.ExportOptions{
				Format: conv.ExportFormatPlainText,
			},
		},
	)
	if err != nil {
		t.Fatalf("exportDestinationPath: %v", err)
	}

	if path != "" {
		t.Fatalf("MCP export path = %q, want inline output", path)
	}
}

func TestExportDestinationPathUsesExplicitMCPOutput(t *testing.T) {
	t.Parallel()
	want := filepath.Join(t.TempDir(), "transcript.txt")
	ctx := withSurface(context.Background(), SurfaceMCP)
	path, err := exportDestinationPath(
		ctx,
		exportPayload{
			ConversationID: "claude:probe",
			Options: conv.ExportOptions{
				Format: conv.ExportFormatPlainText,
			},
			OutputPath: want,
		},
	)
	if err != nil {
		t.Fatalf("exportDestinationPath: %v", err)
	}

	if path != want {
		t.Fatalf("MCP export path = %q, want %q", path, want)
	}
}

func stubExportTranscriptLocal(t *testing.T, exported daemon.ExportResult) {
	t.Helper()
	original := exportTranscriptLocal
	exportTranscriptLocal = func(
		_ context.Context,
		_ string,
		_ conv.ExportOptions,
	) (daemon.ExportResult, error) {
		return exported, nil
	}
	t.Cleanup(func() { exportTranscriptLocal = original })
}

func stubExportTokenSpec(t *testing.T, spec *tokencount.Spec) {
	t.Helper()
	original := lookupExportTokenSpec
	lookupExportTokenSpec = func(_ context.Context, _, _ string) (*tokencount.Spec, error) {
		return spec, nil
	}
	t.Cleanup(func() { lookupExportTokenSpec = original })
}

func renderExportCLIResult(t *testing.T, p exportPayload) string {
	t.Helper()
	ctx := withSurface(context.Background(), SurfaceCLI)
	result, err := runExportTranscriptResult(ctx, p)
	if err != nil {
		t.Fatalf("runExportTranscriptResult: %v", err)
	}

	var out, errOut bytes.Buffer
	err = renderCLIResult(ctx, &out, &errOut, output.FormatText, resultKindArtifact, result)
	if err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	return out.String()
}

func TestExportCLIResultConfirmationIncludesSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.md")
	body := []byte("alpha\nbeta\n")
	stubExportTranscriptLocal(t, daemon.ExportResult{Body: body, Tokens: nil, Truncated: false})
	// The real token lookup builds a conversation index and rescans on a miss. Empty temporary HOME, Clyde XDG, and provider directories confine its reads and writes.
	roots, err := sandbox.NewRoots()
	if err != nil {
		t.Fatalf("create temporary directories: %v", err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(roots.Base) })

	for _, variable := range sandbox.Env(roots) {
		t.Setenv(variable.Name, variable.Value)
	}

	t.Setenv("HOME", filepath.Join(roots.Base, "home"))

	for _, name := range []string{
		"CODEX_HOME",
		"CODEX_SQLITE_HOME",
		"CLYDE_CURSOR_PROJECTS_DIRS",
		"CLYDE_CURSOR_DATA_DIRS",
		"CLYDE_ZED_DATA_DIRS",
		"COPILOT_HOME",
	} {
		directory := filepath.Join(roots.Base, "providers", name)
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatalf("create provider directory %s: %v", directory, err)
		}

		t.Setenv(name, directory)
	}

	out := renderExportCLIResult(
		t,
		exportPayload{
			ConversationID: "claude:probe",
			Options: conv.ExportOptions{
				Format: conv.ExportFormatMarkdown,
			},
			OutputPath: path,
		},
	)

	gotBody, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read export file: %v", err)
	}

	if !bytes.Equal(gotBody, body) {
		t.Fatalf("export file body = %q, want %q", string(gotBody), string(body))
	}

	want := "wrote: " + path + `
  requested
    format: markdown

  final
    lines: 2
    chars: 11
    size:  11 B
`
	if out != want {
		t.Fatalf("write confirmation = %q, want %q", out, want)
	}
}

func TestExportCLIResultConfirmationIncludesTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.md")
	body := []byte("alpha\nbeta\n")
	spec := &tokencount.Spec{
		Family:   tokencount.FamilyClaude,
		Settings: tokencount.Settings{SafetyFactor: 1.3},
	}
	stubExportTokenSpec(t, spec)
	stubExportTranscriptLocal(t, daemon.ExportResult{Body: body, Tokens: nil, Truncated: false})

	out := renderExportCLIResult(
		t,
		exportPayload{
			ConversationID: "claude:probe",
			Options: conv.ExportOptions{
				Format: conv.ExportFormatMarkdown,
			},
			OutputPath: path,
		},
	)

	requested := []statPair{{label: "format", value: "markdown"}}
	stats := bodyStats{estimate: spec.Count(string(body)), requested: requested}
	want := wroteConfirmation(path, body, stats)
	if out != want {
		t.Fatalf("write confirmation = %q, want %q", out, want)
	}
}

func TestExportCLIResultConfirmationPrefersExactTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.md")
	body := []byte("alpha\nbeta\n")
	spec := &tokencount.Spec{Family: tokencount.FamilyClaude, Model: "claude-opus-5-5"}
	stubExportTokenSpec(t, spec)

	exact := tokencount.Estimate{Tokenizer: "anthropic count_tokens", Tokens: 5}
	stubExportTranscriptLocal(
		t,
		daemon.ExportResult{
			Body:      body,
			Tokens:    &exact,
			Truncated: true,
			Original:  &daemon.ExportSize{Lines: 6, Chars: 40, Bytes: 40, Tokens: 12},
		},
	)

	out := renderExportCLIResult(
		t,
		exportPayload{
			ConversationID: "claude:probe",
			Options: conv.ExportOptions{
				Format:    conv.ExportFormatMarkdown,
				MaxTokens: "500k",
			},
			OutputPath: path,
		},
	)

	estimate := spec.Count(string(body))
	want := "wrote: " + path + `
  model: claude-opus-5-5

  requested
    format:     markdown
    max_tokens: 500k

  original
    lines:  6
    chars:  40
    size:   40 B
    tokens: 12 (anthropic count_tokens)

  trimmed
    lines:  -4
    chars:  -29
    size:   -29 B
    tokens: -7 (anthropic count_tokens)

  final
    lines:    2
    chars:    11
    size:     11 B
    tokens:   5 (anthropic count_tokens)
` + fmt.Sprintf("    estimate: %d (%s)\n", estimate.Tokens, estimate.Tokenizer)
	if out != want {
		t.Fatalf("write confirmation = %q, want %q", out, want)
	}
}

func TestExportTailCLIResultPrintsBodyAndStdoutStats(t *testing.T) {
	body := []byte("alpha\nbeta\n")
	exact := tokencount.Estimate{Tokenizer: "anthropic count_tokens", Tokens: 5}
	stubExportTranscriptLocal(t, daemon.ExportResult{Body: body, Tokens: &exact, Truncated: false})
	spec := &tokencount.Spec{Family: tokencount.FamilyClaude}
	stubExportTokenSpec(t, spec)

	var out, errOut bytes.Buffer
	factory := &cli.Factory{
		IOStreams: &cli.IOStreams{In: &bytes.Buffer{}, Out: &out, Err: &errOut},
	}
	root := rootWithChild(exportTailOp().cobraCommand(factory))
	root.SetArgs([]string{"tail", "claude:probe", "--last-n", "5"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	if !bytes.Equal(out.Bytes(), body) {
		t.Fatalf("stdout = %q, want body %q", out.String(), body)
	}

	estimate := spec.Count(string(body))
	want := `wrote: stdout
  requested
    format:              markdown
    whitespace:          dense
    include_compactions: 0
    last_n:              5
    only:                chat, tools

  final
    lines:    2
    chars:    11
    size:     11 B
    tokens:   5 (anthropic count_tokens)
` + fmt.Sprintf("    estimate: %d (%s)\n", estimate.Tokens, estimate.Tokenizer)
	if got := errOut.String(); got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

func TestRenderCLIResultPrintsStdoutStatsToStderr(t *testing.T) {
	body := []byte("alpha\nbeta\n")
	exact := tokencount.Estimate{Tokenizer: "anthropic count_tokens", Tokens: 5}
	result := artifactResult{
		Payload:     nil,
		Body:        body,
		DefaultPath: "",
		Pipe:        true,
		Text:        "",
		InlineText:  "",
		Tokens:      nil,
		ExactTokens: &exact,
	}

	var out, errOut bytes.Buffer
	err := renderCLIResult(
		context.Background(),
		&out,
		&errOut,
		output.FormatText,
		resultKindArtifact,
		result,
	)
	if err != nil {
		t.Fatalf("renderCLIResult: %v", err)
	}

	if !bytes.Equal(out.Bytes(), body) {
		t.Fatalf("stdout = %q, want body %q", out.String(), body)
	}

	want := "wrote: stdout\n  lines:  2\n  chars:  11\n  size:   11 B\n" +
		"  tokens: 5 (anthropic count_tokens)\n"
	if got := errOut.String(); got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

func textOf(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if result == nil {
		t.Fatal("nil result")
	}

	if len(result.Content) != 1 {
		t.Fatalf("content length: got %d, want 1", len(result.Content))
	}

	text, ok := result.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("content type: got %T, want mcp.TextContent", result.Content[0])
	}

	return text.Text
}

func TestExportCopyIdentifiesConversationAndSelection(t *testing.T) {
	body := []byte("resumed reply\n")
	stamp := time.Date(2026, 12, 9, 10, 0, 0, 0, time.FixedZone("PST", -8*60*60))
	stubExportTranscriptLocal(
		t,
		daemon.ExportResult{
			Body: body,
			Summary: &conv.ExportSummary{
				Info: conv.Info{
					Record: conv.Record{
						ID:            "cursor:fixture",
						NativeID:      "fixture",
						Provider:      conv.ProviderCursor,
						Title:         "Resume export",
						WorkspaceRoot: "/workspace",
						Model:         "grok",
						CreatedAt:     stamp,
						UpdatedAt:     stamp.Add(time.Minute),
					},
					Stats:           conv.Stats{TotalMessages: 4, ToolCallCount: 2},
					CompactionCount: 1,
				},
				Selected:      conv.ExportSelection{Messages: 1},
				LastMessageAt: stamp.Add(30 * time.Second),
			},
		},
	)
	stubExportTokenSpec(t, nil)
	var copied []byte
	originalClipboardCopy := clipboardCopy
	clipboardCopy = func(_ context.Context, value []byte) error {
		copied = append([]byte(nil), value...)
		return nil
	}
	t.Cleanup(func() { clipboardCopy = originalClipboardCopy })

	ctx := withCopy(withSurface(context.Background(), SurfaceCLI), true)
	result, err := runExportTranscriptResult(
		ctx,
		exportPayload{
			ConversationID: "Resume export",
			Options:        conv.ExportOptions{Format: conv.ExportFormatPlainText, LastN: 1},
		},
	)
	if err != nil {
		t.Fatalf("export by title: %v", err)
	}

	var out, diagnostic bytes.Buffer
	if err := renderCLIResult(
		ctx,
		&out,
		&diagnostic,
		output.FormatText,
		resultKindArtifact,
		result,
	); err != nil {
		t.Fatalf("render export confirmation: %v", err)
	}

	if !bytes.Equal(copied, body) {
		t.Fatalf("clipboard contains %q, want export body %q", copied, body)
	}

	confirmation := strings.Join(strings.Fields(diagnostic.String()), " ")

	for _, expected := range []string{
		"conversation conversation_id: cursor:fixture",
		"provider: cursor",
		"native_id: fixture",
		"title: Resume export",
		"workspace_root: /workspace",
		"model: grok",
		"created_at: 2026-12-09T18:00:00Z",
		"updated_at: 2026-12-09T18:01:00Z",
		"last_message_at: 2026-12-09T18:00:30Z",
		"total_messages: 4",
		"total_tool_calls: 2",
		"total_compactions: 1",
		"selected_messages: 1",
		"selected_tool_calls: 0",
		"selected_compactions: 0",
		"final lines: 1 chars: 14 size: 14 B",
	} {
		if !strings.Contains(confirmation, expected) {
			t.Errorf("confirmation missing %q:\n%s", expected, diagnostic.String())
		}
	}
}
