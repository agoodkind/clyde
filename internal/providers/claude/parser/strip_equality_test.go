package parser

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// stripFragments combine into texts with mixed-case names, nested tags,
// unclosed tags, headings, and Unicode. U+017F and U+212A fold to the ASCII
// letters s and k in a case-insensitive pattern.
var stripFragments = []string{
	"<system-reminder>",
	"</system-reminder>",
	"<System-Reminder a=\"1\">",
	"</SYSTEM-reminder>",
	"<\u017fystem-reminder>",
	"</\u017fystem-reminder>",
	"<tas\u212a-notification>",
	"</task-notification>",
	"<TASK-notification>",
	"</tas\u212a-Notification>",
	"<command-name>",
	"</command-name>",
	"<Command-Args>",
	"</command-args>",
	"<local-command-other x>",
	"</local-command-other>",
	"<local-command-stdout>",
	"</local-command-stdout>",
	"<bash-input>",
	"</bash-input>",
	"<BASH-stderr>",
	"</bash-stderr>",
	"<user-prompt-submit-hook>",
	"</user-prompt-submit-hook>",
	"<User-Prompt-\u017fubmit-Hoo\u212a>",
	"</USER-prompt-submit-hook>",
	"UserPromptSubmit hook additional context:",
	"SessionStart hook additional context:",
	"SessionStart HOOK additional context:",
	"Stop hook feedback:",
	"PreToolUse hook feedback: x",
	"<",
	"/",
	">",
	"</",
	"<b>",
	"</b>",
	"\n",
	"\r\n",
	"  ",
	"\u00a0",
	"\u2028",
	"text",
	"h\u00e9llo \u4e16\u754c",
	"\U0001f642",
	"\xff\xfe",
	"\x00",
}

const (
	stripRandomTexts    = 20000
	stripMaxFragments   = 12
	stripRandomSeed     = 1
	stripRandomSequence = 2
)

// referenceStripSystemTags is stripSystemTags without the literal checks.
func referenceStripSystemTags(s string) (string, int) {
	count := len(systemTagRe.FindAllStringIndex(s, -1))
	s = systemTagRe.ReplaceAllString(s, "")

	for _, re := range noisePatterns {
		count += len(re.FindAllStringIndex(s, -1))
		s = re.ReplaceAllString(s, "")
	}

	if idx := strings.Index(s, "<"); idx == 0 {
		if end := strings.Index(s, ">"); end > 0 && end < 80 {
			s = s[end+1:]
			count++
		}
	}

	return strings.TrimSpace(s), count
}

// referenceStripInjectedText is stripInjectedText without the literal checks.
func referenceStripInjectedText(s string) (string, int) {
	count := 0

	for _, re := range injectedPatterns {
		count += len(re.FindAllStringIndex(s, -1))
		s = re.ReplaceAllString(s, "")
	}

	lastHeading := -1

	for _, headingRe := range injectedContextHeadingRes {
		for _, match := range headingRe.FindAllStringIndex(s, -1) {
			if match[0] > lastHeading {
				lastHeading = match[0]
			}
		}
	}

	if lastHeading >= 0 {
		s = s[:lastHeading]
		count++
	}

	if strings.Contains(s, "hook feedback:") {
		var keep []string

		for line := range strings.SplitSeq(s, "\n") {
			if hasInjectedFeedbackPrefix(strings.TrimSpace(line)) {
				count++

				continue
			}

			keep = append(keep, line)
		}

		s = strings.Join(keep, "\n")
	}

	return strings.TrimSpace(s), count
}

func checkStripEquality(t *testing.T, text string) {
	t.Helper()

	got, gotCount := stripSystemTags(text)
	want, wantCount := referenceStripSystemTags(text)
	if got != want || gotCount != wantCount {
		t.Fatalf("stripSystemTags(%q) = %q, %d; want %q, %d", text, got, gotCount, want, wantCount)
	}

	got, gotCount = stripInjectedText(text)
	want, wantCount = referenceStripInjectedText(text)
	if got != want || gotCount != wantCount {
		t.Fatalf(
			"stripInjectedText(%q) = %q, %d; want %q, %d",
			text,
			got,
			gotCount,
			want,
			wantCount,
		)
	}
}

func TestStripFunctionsEqualUnconditionalPatterns(t *testing.T) {
	t.Parallel()

	random := rand.New(rand.NewPCG(stripRandomSeed, stripRandomSequence))

	for range stripRandomTexts {
		var builder strings.Builder

		for range random.IntN(stripMaxFragments) {
			builder.WriteString(stripFragments[random.IntN(len(stripFragments))])
		}

		checkStripEquality(t, builder.String())
	}
}

func FuzzStripFunctionsEqualUnconditionalPatterns(f *testing.F) {
	for _, fragment := range stripFragments {
		f.Add(fragment + "body" + fragment)
	}

	f.Add("a<System-Reminder>b<system-reminder>c</SYSTEM-REMINDER>d</system-reminder>e")
	f.Add("a\nSessionStart hook additional context: b\nUserPromptSubmit hook additional context:")
	f.Fuzz(func(t *testing.T, text string) {
		checkStripEquality(t, text)
	})
}

func BenchmarkStripUserText(b *testing.B) {
	plain := strings.Repeat("plain words of a long prompt with x < y and more\n", 200)
	tagged := plain + "<system-reminder>" + plain + "</system-reminder>"

	for _, example := range []struct {
		name string
		text string
	}{
		{name: "plain", text: plain},
		{name: "tagged", text: tagged},
	} {
		b.Run(
			example.name+"/before",
			func(b *testing.B) {
				b.ReportAllocs()

				for b.Loop() {
					text, _ := referenceStripInjectedText(example.text)
					referenceStripSystemTags(text)
				}
			},
		)
		b.Run(
			example.name+"/after",
			func(b *testing.B) {
				b.ReportAllocs()

				for b.Loop() {
					text, _ := stripInjectedText(example.text)
					stripSystemTags(text)
				}
			},
		)
	}
}
