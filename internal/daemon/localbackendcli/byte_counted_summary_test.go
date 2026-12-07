package localbackendcli_test

import (
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/reorienttag"
)

func TestExportPreservesOriginalByteCountedSummaryWithAllContent(t *testing.T) {
	const wrapper = "<pre-compaction-transcript>\n<clyde-transcript-format version=\"2\"/>\n" +
		"<segment role=\"assistant\" kind=\"thinking\" bytes=\"6\">\nreason\n</segment>\n</pre-compaction-transcript>"
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "probe", injectedProbeSession+".jsonl")
	installLocalProofTranscript(
		t,
		path,
		injectedProbeSummaryTranscript(
			t,
			injectedProbeSession,
			injectedProbeSummaryPreface+wrapper,
		),
	)
	export := injectedProbeExport{
		provider: injectedProbeClaude,
		session:  injectedProbeSession,
		only:     injectedProbeAll,
	}
	body := injectedProbeCLI(
		t,
		buildClydeCLI(t),
		environmentWith(localProofProviderEnvironment(t, home)...),
		export,
	)
	if !strings.Contains(body, strings.Trim(injectedProbeJSON(t, wrapper), `"`)) {
		t.Fatalf("complete export changed the historical wrapper:\n%s", body)
	}
}

func TestExportRecoversMatchingByteCountedSummaryFromForkParent(t *testing.T) {
	binary := buildClydeCLI(t)
	home := t.TempDir()
	project := filepath.Join(
		home,
		".claude",
		"projects",
		strings.ReplaceAll(injectedProbeWorkspace, "/", "-"),
	)
	thinking := recoveryProbeThinking + "\n\n"
	request := []recoveryMessage{
		recoveryStringMessage(t, "user", recoveryProbeFirstQuestion),
		recoveryPartsMessage(
			"assistant",
			recoveryThinkingPart(t, thinking),
			recoveryTextPart(t, recoveryProbeAssistantChat),
		),
		recoveryStringMessage(t, "user", recoveryProbeLastBefore),
	}
	thinkingFrame := reorienttag.EncodeSegmentV2(reorienttag.Segment{
		Role: reorienttag.SegmentRoleAssistant,
		Kind: reorienttag.SegmentKindThinking,
		Text: thinking,
	})
	chatFrame := reorienttag.EncodeSegmentV2(reorienttag.Segment{
		Role: reorienttag.SegmentRoleAssistant,
		Kind: reorienttag.SegmentKindChat,
		Text: recoveryProbeAssistantChat,
	})
	protected := reorienttag.PreCompactionTranscriptOpen + "\n" +
		reorienttag.TranscriptFormatMarkerV2 + "\n" + thinkingFrame + "\n\n" + chatFrame + "\n" +
		reorienttag.PreCompactionTranscriptClose
	wrapper := strings.ReplaceAll(protected, "\n\n\n", "\n\n")
	summary := injectedProbeSummaryPreface + recoveryProbeProseOne + "\n\n" + wrapper
	parent := recoveryProbeLines{session: recoveryProbeSession}
	parent.requests(request, []int{0, 1, 2}, "request-before-fork", 0)
	parent.postCompaction(t, "request-after-compact", recoveryProbePostSummary)
	parent.summary(t, 19, 18, summary)
	installLocalProofTranscript(
		t,
		filepath.Join(project, parent.session+".jsonl"),
		strings.Join(parent.lines, "\n")+"\n",
	)

	for _, test := range []struct {
		session string
		summary string
	}{
		{session: injectedProbeSession, summary: summary},
		{session: recoveryProbeCorruptSession, summary: wrapper},
	} {
		child := recoveryProbeLines{
			session: test.session,
			lines: []string{
				`{"type":"derived-from","sessionId":"` + test.session + `","sessions":[{"type":"claude_code_session","id":"` + parent.session + `","via":"fork"}]}`,
			},
		}
		child.summary(t, 19, 18, test.summary)
		child.after(t)
		installLocalProofTranscript(
			t,
			filepath.Join(project, child.session+".jsonl"),
			strings.Join(child.lines, "\n")+"\n",
		)
		export := injectedProbeExport{
			provider: injectedProbeClaude,
			session:  child.session,
			only:     injectedProbeChatOnly,
		}
		stdout, stderr, err := runInjectedProbeCLI(
			t,
			binary,
			environmentWith(localProofProviderEnvironment(t, home)...),
			export,
		)
		if test.summary != summary {
			if err == nil || stdout != "" || !strings.Contains(
				stderr,
				injectedProbeUUID(recoveryProbeSummaryIndex),
			) {
				t.Fatalf("export of different source summary returned %v: %s", err, stderr)
			}

			continue
		}

		if err != nil {
			t.Fatalf("export of inherited summary failed: %v: %s", err, stderr)
		}

		if !strings.Contains(
			stdout,
			recoveryProbeAssistantChat,
		) || strings.Contains(stdout, recoveryProbeThinking) {
			t.Fatalf("chat export of inherited summary selected incorrect content:\n%s", stdout)
		}
	}
}
