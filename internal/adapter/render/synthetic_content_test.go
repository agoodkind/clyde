package render

import (
	"strings"
	"testing"
)

func TestFormatSyntheticContentReasoningWrapsBody(t *testing.T) {
	got := FormatSyntheticContent(SyntheticReasoning, "first line\nsecond line")
	if !strings.Contains(got, "<!--clyde-thinking-->") {
		t.Fatalf("missing reasoning open marker: %q", got)
	}

	if !strings.Contains(got, "<!--/clyde-thinking-->") {
		t.Fatalf("missing reasoning close marker: %q", got)
	}

	if !strings.Contains(got, "> first line\n> second line") {
		t.Fatalf("missing blockquote body: %q", got)
	}
}

func TestFormatSyntheticContentNoticeWrapsBody(t *testing.T) {
	got := FormatSyntheticContent(SyntheticNotice, "⚠️ You have about 7% left.")
	if !strings.Contains(got, "<!--clyde-notice-->") ||
		!strings.Contains(got, "<!--/clyde-notice-->") {
		t.Fatalf("missing notice markers: %q", got)
	}

	if !strings.Contains(got, "> ⚠️ You have about 7% left.") {
		t.Fatalf("missing blockquote body: %q", got)
	}
}

func TestFormatSyntheticContentEmptyBodyReturnsEmpty(t *testing.T) {
	if got := FormatSyntheticContent(SyntheticNotice, "   "); got != "" {
		t.Fatalf("empty body=%q want empty", got)
	}
}

func TestExtractSyntheticPartsSingleThinking(t *testing.T) {
	in := FormatSyntheticContent(SyntheticReasoning, "internal scratch")
	parts := ExtractSyntheticParts(in)
	if len(parts) != 1 {
		t.Fatalf("want 1 part, got %d: %#v", len(parts), parts)
	}

	if parts[0].Kind != SyntheticKindThinking {
		t.Fatalf("kind=%q want %q", parts[0].Kind, SyntheticKindThinking)
	}

	if parts[0].Body != "internal scratch" {
		t.Fatalf("body=%q want %q", parts[0].Body, "internal scratch")
	}
}

func TestExtractSyntheticPartsParsesStreamedThinkingStyles(t *testing.T) {
	const reasoning = "**Checking candidate**\nless < more & </details>\nsecond line"
	const answer = "answer"

	for _, mode := range []ReasoningRenderMode{
		ReasoningRenderModeDualSurface,
		ReasoningRenderModeDetails,
		ReasoningRenderModeReasoningContentOnly,
	} {
		t.Run(
			string(mode),
			func(t *testing.T) {
				renderer := NewEventRendererWithOptions(
					"request",
					"alias",
					"codex",
					nil,
					EventRendererOptions{
						ReasoningRenderMode: mode,
					},
				)
				var content strings.Builder

				for _, event := range []Event{
					ReasoningSignaled{ItemID: "rs_test"},
					ReasoningDelta{Text: reasoning},
					ReasoningFinished{EncryptedContent: "test-opaque"},
					TextDelta{Text: answer},
				} {
					for _, chunk := range renderer.HandleEvent(event) {
						content.WriteString(chunk.Choices[0].Delta.Content)
					}
				}

				if mode == ReasoningRenderModeDetails &&
					!strings.Contains(content.String(), "</summary>\n\n**Checking candidate**\n") {
					t.Fatalf("details body needs its own Markdown block: %q", content.String())
				}

				parts := ExtractSyntheticParts(content.String())
				if mode == ReasoningRenderModeReasoningContentOnly {
					if len(parts) != 1 || parts[0].Kind != SyntheticKindText ||
						parts[0].Body != answer {
						t.Fatalf("off mode parsed as %+v, want only the answer", parts)
					}

					return
				}

				if len(
					parts,
				) != 2 || parts[0].Kind != SyntheticReasoning || parts[0].Body != reasoning ||
					parts[0].Ref != "rs_test" || parts[0].Encrypted != "test-opaque" ||
					parts[1].Body != answer {
					t.Fatalf("parsed parts = %+v for %q", parts, content.String())
				}
			},
		)
	}
}

func TestExtractSyntheticPartsReadsLegacyDetails(t *testing.T) {
	const legacy = "<!--clyde-thinking-->\n\n<details><summary>Thinking...</summary>less &lt; more<br>second line</details>\n<!--/clyde-thinking-->\n\nanswer"
	parts := ExtractSyntheticParts(legacy)
	if len(parts) != 2 || parts[0].Kind != SyntheticReasoning ||
		parts[0].Body != "less < more\nsecond line" || parts[1].Body != "answer" {
		t.Fatalf("legacy details parsed as %+v", parts)
	}
}

func TestExtractSyntheticPartsMixedTextThinkingText(t *testing.T) {
	thinking := FormatSyntheticContent(SyntheticReasoning, "the model thought hard")
	in := "Hello there.\n\n" + thinking + "\n\nFinal answer."
	parts := ExtractSyntheticParts(in)
	if len(parts) != 3 {
		t.Fatalf("want 3 parts, got %d: %#v", len(parts), parts)
	}

	if parts[0].Kind != SyntheticKindText || !strings.HasPrefix(parts[0].Body, "Hello there.") {
		t.Fatalf("part0=%#v", parts[0])
	}

	if parts[1].Kind != SyntheticKindThinking || parts[1].Body != "the model thought hard" {
		t.Fatalf("part1=%#v", parts[1])
	}

	if parts[2].Kind != SyntheticKindText || !strings.Contains(parts[2].Body, "Final answer.") {
		t.Fatalf("part2=%#v", parts[2])
	}
}

func TestExtractSyntheticPartsMultipleConsecutiveThinking(t *testing.T) {
	a := FormatSyntheticContent(SyntheticReasoning, "first pass")
	b := FormatSyntheticContent(SyntheticReasoning, "second pass")
	in := a + b + "Done."
	parts := ExtractSyntheticParts(in)
	if len(parts) != 3 {
		t.Fatalf("want 3 parts, got %d: %#v", len(parts), parts)
	}

	if parts[0].Kind != SyntheticKindThinking || parts[0].Body != "first pass" {
		t.Fatalf("part0=%#v", parts[0])
	}

	if parts[1].Kind != SyntheticKindThinking || parts[1].Body != "second pass" {
		t.Fatalf("part1=%#v", parts[1])
	}

	if parts[2].Kind != SyntheticKindText || parts[2].Body != "Done." {
		t.Fatalf("part2=%#v", parts[2])
	}
}

// TestExtractSyntheticPartsMentionedOpenDoesNotAbsorbLaterPair reproduces
// the merge-gate blocker: a lone open marker mentioned in prose (e.g. an
// assistant reply explaining the marker format, ordinary traffic in this
// repository), followed later by a real, unrelated complete envelope. A
// single regex spanning open...(lazily-anything)...close would pair the
// FIRST open (the mention) with the NEXT close (the real envelope's),
// deleting every sentence and code fence in between along with the real
// envelope's own open marker. Sequential pairing must instead leave the
// mention as ordinary text and correctly pair only the real envelope.
func TestExtractSyntheticPartsMentionedOpenDoesNotAbsorbLaterPair(t *testing.T) {
	mention := "Here is the open marker: `<!--clyde-thinking-->`. "
	sentence1 := "This sentence sits entirely outside any envelope. "
	sentence2 := "So does this one, with a code fence: ```go\nfunc f() {}\n``` "
	real := FormatSyntheticContent(SyntheticReasoning, "genuine reasoning")
	trailing := "Final answer after the real block."
	in := mention + sentence1 + sentence2 + real + trailing

	parts := ExtractSyntheticParts(in)
	if len(parts) != 3 {
		t.Fatalf("want 3 parts, got %d: %#v", len(parts), parts)
	}

	if parts[0].Kind != SyntheticKindText {
		t.Fatalf("part0 kind=%q want text: %#v", parts[0].Kind, parts[0])
	}

	for _, want := range []string{mention, sentence1, sentence2} {
		if !strings.Contains(parts[0].Body, want) {
			t.Fatalf(
				"part0=%q, want it to contain %q (prose around the mention must survive untouched)",
				parts[0].Body,
				want,
			)
		}
	}

	if parts[1].Kind != SyntheticKindThinking || parts[1].Body != "genuine reasoning" {
		t.Fatalf(
			"part1=%#v, want the real envelope's own body, not the text spanning both markers",
			parts[1],
		)
	}

	if parts[2].Kind != SyntheticKindText || !strings.Contains(parts[2].Body, trailing) {
		t.Fatalf("part2=%#v, want %q preserved", parts[2], trailing)
	}
}

func TestExtractSyntheticPartsNoticeMaterializes(t *testing.T) {
	notice := FormatSyntheticContent(SyntheticNotice, "⚠️ heads up")
	parts := ExtractSyntheticParts(notice + "Body.")
	if len(parts) != 2 {
		t.Fatalf("want 2 parts, got %d: %#v", len(parts), parts)
	}

	if parts[0].Kind != SyntheticKindNotice || parts[0].Body != "⚠️ heads up" {
		t.Fatalf("part0=%#v", parts[0])
	}

	if parts[1].Kind != SyntheticKindText || parts[1].Body != "Body." {
		t.Fatalf("part1=%#v", parts[1])
	}
}

// TestExtractSyntheticPartsPreservesIndentationAfterClose asserts that
// content immediately following a close marker keeps its own leading
// whitespace. The close marker's own decorative blank line (the "\n\n"
// SyntheticContentCloseWithAttrs always appends) is consumed, but a space
// or tab that belongs to the next line's own content, e.g. an indented
// code block, is not: only a newline run is decoration, never a run that
// includes non-newline whitespace.
func TestExtractSyntheticPartsPreservesIndentationAfterClose(t *testing.T) {
	notice := FormatSyntheticContent(SyntheticNotice, "heads up")
	in := notice + "    indented code line"

	parts := ExtractSyntheticParts(in)
	if len(parts) != 2 {
		t.Fatalf("want 2 parts, got %d: %#v", len(parts), parts)
	}

	if parts[0].Kind != SyntheticKindNotice {
		t.Fatalf("part0 kind=%q want notice: %#v", parts[0].Kind, parts[0])
	}

	if parts[1].Kind != SyntheticKindText || parts[1].Body != "    indented code line" {
		t.Fatalf(
			"part1=%#v, want text %q with leading indentation intact",
			parts[1],
			"    indented code line",
		)
	}
}

func TestExtractSyntheticPartsIdempotentOnPlainText(t *testing.T) {
	in := "Just a normal answer."
	parts := ExtractSyntheticParts(in)
	if len(parts) != 1 || parts[0].Kind != SyntheticKindText || parts[0].Body != in {
		t.Fatalf("plain text round trip failed: %#v", parts)
	}
}

func TestExtractSyntheticPartsEmptyReturnsNil(t *testing.T) {
	if got := ExtractSyntheticParts(""); got != nil {
		t.Fatalf("empty input should return nil, got %#v", got)
	}
}

func TestSyntheticContentOpenWithRefEmbedsAttribute(t *testing.T) {
	open := SyntheticContentOpenWithRef(SyntheticReasoning, "rs_abc123", OriginUnknown)
	if !strings.HasPrefix(open, `<!--clyde-thinking data-ref="rs_abc123"-->`) {
		t.Fatalf("open with ref should prefix marker with data-ref: %q", open)
	}
}

func TestSyntheticContentOpenWithEmptyRefMatchesLegacyShape(t *testing.T) {
	withEmpty := SyntheticContentOpenWithRef(SyntheticReasoning, "", OriginUnknown)
	legacy := SyntheticContentOpen(SyntheticReasoning)
	if withEmpty != legacy {
		t.Fatalf(
			"empty ref must round-trip to legacy shape:\n with-ref: %q\n legacy:   %q",
			withEmpty,
			legacy,
		)
	}
}

func TestExtractSyntheticPartsCarriesRefAttribute(t *testing.T) {
	in := SyntheticContentOpenWithRef(SyntheticReasoning, "rs_xyz789", OriginUnknown) +
		formatSyntheticBody(syntheticContentSpecs[SyntheticReasoning], "with ref", true) +
		SyntheticContentClose(SyntheticReasoning)
	parts := ExtractSyntheticParts(in)
	if len(parts) != 1 {
		t.Fatalf("want 1 part, got %d: %#v", len(parts), parts)
	}

	if parts[0].Kind != SyntheticKindThinking {
		t.Fatalf("kind=%q want %q", parts[0].Kind, SyntheticKindThinking)
	}

	if parts[0].Body != "with ref" {
		t.Fatalf("body=%q want %q", parts[0].Body, "with ref")
	}

	if parts[0].Ref != "rs_xyz789" {
		t.Fatalf("ref=%q want %q", parts[0].Ref, "rs_xyz789")
	}
}

func TestExtractSyntheticPartsLegacyMarkerHasEmptyRef(t *testing.T) {
	in := FormatSyntheticContent(SyntheticReasoning, "no ref attribute")
	parts := ExtractSyntheticParts(in)
	if len(parts) != 1 {
		t.Fatalf("want 1 part, got %d: %#v", len(parts), parts)
	}

	if parts[0].Ref != "" {
		t.Fatalf("legacy marker should yield empty ref, got %q", parts[0].Ref)
	}

	if parts[0].Encrypted != "" {
		t.Fatalf("legacy marker should yield empty encrypted, got %q", parts[0].Encrypted)
	}
}

func TestSyntheticContentCloseWithEncryptedEmbedsAttribute(t *testing.T) {
	close := SyntheticContentCloseWithAttrs(SyntheticReasoning, "ENCBYTES", "")
	if !strings.Contains(close, `<!--/clyde-thinking data-encrypted="ENCBYTES"-->`) {
		t.Fatalf("close with encrypted should embed attribute: %q", close)
	}
}

func TestSyntheticContentCloseWithEmptyEncryptedMatchesLegacyShape(t *testing.T) {
	withEmpty := SyntheticContentCloseWithAttrs(SyntheticReasoning, "", "")
	legacy := SyntheticContentClose(SyntheticReasoning)
	if withEmpty != legacy {
		t.Fatalf(
			"empty encrypted must match legacy close shape:\n with-encrypted: %q\n legacy:        %q",
			withEmpty,
			legacy,
		)
	}
}

// End-to-end round-trip: a marker emitted with both data-ref on the open
// AND data-encrypted on the close survives ExtractSyntheticParts unchanged.
// This is the contract Cursor's transcript relies on to carry the
// codex-rs encrypted_content blob between turns without an external store.
func TestExtractSyntheticPartsRoundTripsEncryptedAttribute(t *testing.T) {
	in := SyntheticContentOpenWithRef(SyntheticReasoning, "rs_inline", OriginUnknown) +
		formatSyntheticBody(syntheticContentSpecs[SyntheticReasoning], "deep thoughts", true) +
		SyntheticContentCloseWithAttrs(SyntheticReasoning, "OPAQUE_BASE64_BLOB==", "")
	parts := ExtractSyntheticParts(in)
	if len(parts) != 1 {
		t.Fatalf("want 1 part, got %d: %#v", len(parts), parts)
	}

	if parts[0].Kind != SyntheticKindThinking {
		t.Fatalf("kind=%q want %q", parts[0].Kind, SyntheticKindThinking)
	}

	if parts[0].Ref != "rs_inline" {
		t.Fatalf("ref=%q want rs_inline", parts[0].Ref)
	}

	if parts[0].Body != "deep thoughts" {
		t.Fatalf("body=%q want deep thoughts", parts[0].Body)
	}

	if parts[0].Encrypted != "OPAQUE_BASE64_BLOB==" {
		t.Fatalf("encrypted=%q want OPAQUE_BASE64_BLOB==", parts[0].Encrypted)
	}
}

// TestSyntheticContentCloseWithAttrsEmbedsSignatureAttribute asserts that
// a non-empty signature is rendered as the new sibling `data-signature`
// attribute on the close marker (peer of `data-encrypted`). This is the
// Anthropic per-thinking-block carrier the inbound mapper reads on the
// next turn so the round-tripped thinking content block passes signature
// validation upstream.
func TestSyntheticContentCloseWithAttrsEmbedsSignatureAttribute(t *testing.T) {
	close := SyntheticContentCloseWithAttrs(SyntheticReasoning, "", "SIGBYTES")
	if !strings.Contains(close, `<!--/clyde-thinking data-signature="SIGBYTES"-->`) {
		t.Fatalf("close with signature should embed attribute: %q", close)
	}
}

// TestExtractSyntheticPartsRoundTripsSignatureAttribute is the
// signature-only twin of the encrypted-only round trip: a thinking
// envelope with `data-signature` on the close survives through
// ExtractSyntheticParts as the Signature field on the produced part.
func TestExtractSyntheticPartsRoundTripsSignatureAttribute(t *testing.T) {
	in := SyntheticContentOpen(SyntheticReasoning) +
		formatSyntheticBody(syntheticContentSpecs[SyntheticReasoning], "deliberation", true) +
		SyntheticContentCloseWithAttrs(SyntheticReasoning, "", "SIG_VALUE_BASE64==")
	parts := ExtractSyntheticParts(in)
	if len(parts) != 1 {
		t.Fatalf("want 1 part, got %d: %#v", len(parts), parts)
	}

	if parts[0].Kind != SyntheticKindThinking {
		t.Fatalf("kind=%q want %q", parts[0].Kind, SyntheticKindThinking)
	}

	if parts[0].Body != "deliberation" {
		t.Fatalf("body=%q want deliberation", parts[0].Body)
	}

	if parts[0].Encrypted != "" {
		t.Fatalf("encrypted=%q want empty when only signature is set", parts[0].Encrypted)
	}

	if parts[0].Signature != "SIG_VALUE_BASE64==" {
		t.Fatalf("signature=%q want SIG_VALUE_BASE64==", parts[0].Signature)
	}
}

// TestExtractSyntheticPartsCoexistsEncryptedAndSignature asserts that a
// close marker carrying BOTH `data-encrypted` (Codex) and
// `data-signature` (Anthropic) is parsed without conflict. Both
// providers write the attribute they own and the other is left empty;
// the captureRE preserves the fixed order (encrypted first, signature
// second) that the init() comments document.
func TestExtractSyntheticPartsCoexistsEncryptedAndSignature(t *testing.T) {
	in := SyntheticContentOpenWithRef(SyntheticReasoning, "rs_co", OriginUnknown) +
		formatSyntheticBody(syntheticContentSpecs[SyntheticReasoning], "co thinking", true) +
		SyntheticContentCloseWithAttrs(
			SyntheticReasoning,
			"ENC_VALUE_BASE64==",
			"SIG_VALUE_BASE64==",
		)
	parts := ExtractSyntheticParts(in)
	if len(parts) != 1 {
		t.Fatalf("want 1 part, got %d: %#v", len(parts), parts)
	}

	got := parts[0]
	if got.Ref != "rs_co" {
		t.Fatalf("ref=%q want rs_co", got.Ref)
	}

	if got.Body != "co thinking" {
		t.Fatalf("body=%q want co thinking", got.Body)
	}

	if got.Encrypted != "ENC_VALUE_BASE64==" {
		t.Fatalf("encrypted=%q want ENC_VALUE_BASE64==", got.Encrypted)
	}

	if got.Signature != "SIG_VALUE_BASE64==" {
		t.Fatalf("signature=%q want SIG_VALUE_BASE64==", got.Signature)
	}
}

func TestFormatSyntheticContentDeltaWithRefEmbedsAttributeOnOpen(t *testing.T) {
	open := FormatSyntheticContentDeltaWithRef(
		SyntheticReasoning,
		true,
		true,
		"rs_delta",
		OriginUnknown,
		"first",
	)
	if !strings.HasPrefix(open, `<!--clyde-thinking data-ref="rs_delta"-->`) {
		t.Fatalf("open delta with ref must carry attribute: %q", open)
	}

	cont := FormatSyntheticContentDeltaWithRef(
		SyntheticReasoning,
		false,
		false,
		"rs_delta",
		OriginUnknown,
		"\nsecond",
	)
	if strings.Contains(cont, "data-ref=") {
		t.Fatalf("continuation delta must not repeat the data-ref attribute: %q", cont)
	}
}

func TestFormatSyntheticContentDeltaContinuesOpenBlockWithoutHeader(t *testing.T) {
	open := FormatSyntheticContentDeltaWithRef(
		SyntheticReasoning,
		true,
		true,
		"",
		OriginUnknown,
		"first",
	)
	if !strings.HasPrefix(open, "<!--clyde-thinking-->") {
		t.Fatalf("first delta missing open marker: %q", open)
	}

	if !strings.HasSuffix(open, "> first") {
		t.Fatalf("open delta should start fresh blockquote line: %q", open)
	}

	cont := FormatSyntheticContentDeltaWithRef(
		SyntheticReasoning,
		false,
		false,
		"",
		OriginUnknown,
		"\nsecond",
	)
	if strings.Contains(cont, "<!--clyde-thinking-->") {
		t.Fatalf("continuation delta should not re-emit open marker: %q", cont)
	}

	if cont != "\n> second" {
		t.Fatalf("continuation should turn its own newlines into quoted lines: %q", cont)
	}
}

// TestFormatSyntheticContentDeltaPrefixesFirstBodyAfterStandaloneOpen
// covers the case where the open marker shipped in its own delta
// (handleReasoningSignaled and the placeholder branch both do this).
// The body delta that follows carries open=false but leadingQuote=true
// because no body line has been emitted yet. Without the leading `> `
// the body lands at column 0 after the header's `> \n` and breaks the
// markdown blockquote rendered in Cursor BYOK.
func TestFormatSyntheticContentDeltaPrefixesFirstBodyAfterStandaloneOpen(t *testing.T) {
	openMarker := SyntheticContentOpenWithRef(SyntheticReasoning, "", OriginCodex)
	body := FormatSyntheticContentDeltaWithRef(
		SyntheticReasoning,
		false,
		true,
		"",
		OriginCodex,
		"The first body line",
	)
	if strings.Contains(body, "<!--clyde-thinking") {
		t.Fatalf("body delta must not re-emit open marker: %q", body)
	}

	if !strings.HasPrefix(body, "> ") {
		t.Fatalf("first body delta after standalone open must start with `> `: %q", body)
	}

	concatenated := openMarker + body
	for idx, line := range strings.Split(concatenated, "\n") {
		if strings.HasPrefix(line, "<!--") || line == "" {
			continue
		}

		if !strings.HasPrefix(line, ">") {
			t.Fatalf(
				"line %d not blockquote-prefixed in concatenated stream: %q\nfull: %q",
				idx,
				line,
				concatenated,
			)
		}
	}
}

// TestExtractSyntheticPartsRedactedThinkingRoundTrip asserts that the
// redacted_thinking marker pair survives a Format -> Extract round trip.
// The opaque base64 blob rides on the close marker as `data-encrypted`
// (the same attribute carrier as the Codex encrypted_content blob); the
// kind disambiguates the byte semantics. Two cases are covered: an
// embedded user-facing placeholder body and an empty body. Both must
// expose the recovered Encrypted attribute on the produced part.
func TestExtractSyntheticPartsRedactedThinkingRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "with_placeholder_body", body: "[redacted]"},
		{name: "empty_body", body: ""},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				open := SyntheticContentOpen(SyntheticRedactedThinking)
				decorated := formatSyntheticBody(
					syntheticContentSpecs[SyntheticRedactedThinking],
					tc.body,
					true,
				)
				closeMarker := SyntheticContentCloseWithAttrs(
					SyntheticRedactedThinking,
					"REDACTED_BLOB_BASE64==",
					"",
				)
				in := open + decorated + closeMarker
				parts := ExtractSyntheticParts(in)
				if len(parts) != 1 {
					t.Fatalf("want 1 part, got %d: %#v", len(parts), parts)
				}

				got := parts[0]
				if got.Kind != SyntheticRedactedThinking {
					t.Fatalf("kind=%q want %q", got.Kind, SyntheticRedactedThinking)
				}

				if got.Body != tc.body {
					t.Fatalf("body=%q want %q", got.Body, tc.body)
				}

				if got.Encrypted != "REDACTED_BLOB_BASE64==" {
					t.Fatalf("encrypted=%q want REDACTED_BLOB_BASE64==", got.Encrypted)
				}

				if got.Signature != "" {
					t.Fatalf("signature=%q want empty for redacted_thinking", got.Signature)
				}
			},
		)
	}
}

// TestMaterializeSyntheticPartsRedactedThinking asserts that a
// SyntheticRedactedThinking part materializes into a single
// MaterializedKindNativeRedactedThinking output under
// MaterializeNativeThinkingBlock and zero outputs under the other
// strategies (drop, plain text concat, passthrough). The opaque blob
// rides on the materialized Body so the Anthropic mapper can forward it
// as `{"type":"redacted_thinking","data":Body}`.
func TestMaterializeSyntheticPartsRedactedThinking(t *testing.T) {
	parts := []SyntheticPart{
		{
			Kind:      SyntheticRedactedThinking,
			Body:      "[redacted]",
			Encrypted: "OPAQUE_BLOB==",
		},
	}
	got := MaterializeSyntheticParts(parts, MaterializeNativeThinkingBlock)
	if len(got) != 1 {
		t.Fatalf("want 1 materialized part, got %d: %#v", len(got), got)
	}

	if got[0].Kind != MaterializedKindNativeRedactedThinking {
		t.Fatalf("kind=%q want %q", got[0].Kind, MaterializedKindNativeRedactedThinking)
	}

	if got[0].Body != "OPAQUE_BLOB==" {
		t.Fatalf("body=%q want OPAQUE_BLOB==", got[0].Body)
	}

	for _, strategy := range []MaterializationStrategy{
		MaterializeDrop,
		MaterializePlainTextConcat,
		MaterializePassthrough,
	} {
		out := MaterializeSyntheticParts(parts, strategy)
		if len(out) != 0 {
			t.Fatalf("strategy=%q want zero materialized, got %d: %#v", strategy, len(out), out)
		}
	}
}
