package status

import (
	"errors"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/conversation"
	daemonsvc "goodkind.io/clyde/internal/daemon"
	lmstatus "goodkind.io/lm-semantic-search/status"
)

func testSnapshot() statusSnapshot {
	return statusSnapshot{
		readAt: time.Unix(1770000000, 0).UTC(),
		report: daemonsvc.StatusReport{
			LaunchdTarget:          "gui/501/io.goodkind.clyde.daemon",
			LaunchdError:           "",
			SupervisorPID:          321,
			DaemonSocketPath:       "/tmp/run/clyde/daemon.sock",
			DaemonSocketExists:     true,
			DaemonResponding:       true,
			DaemonError:            "",
			SupervisorSocketPath:   "/tmp/run/clyde/daemon.supervisor.sock",
			SupervisorSocketExists: true,
			SupervisorResponding:   true,
			SupervisorError:        "",
			SupervisorFingerprint:  "development",
			WorkerPIDs:             []int{654},
			WorkerError:            "",
			Runtime: &daemonsvc.RuntimeStatus{
				Listeners: []daemonsvc.BoundListenerStatus{
					{Name: "adapter", Network: "tcp", Address: "[::1]:21434"},
					{Name: "adapter.cursor", Network: "tcp", Address: "[::1]:21435"},
				},
			},
		},
		freshness: conversation.SearchFreshness{
			Manifest:     2900,
			Needed:       3,
			Embedded:     2897,
			Pending:      3,
			LastSyncUnix: 1770000000,
		},
		freshnessErr: nil,
		providers: daemonsvc.ProviderStatsSnapshot{
			Providers:    nil,
			LoadedAtUnix: 0,
		},
		providersErr: nil,
		mitm: daemonsvc.MITMStatus{
			Listeners: []daemonsvc.MITMListenerStatus{
				{ID: "claude-code", Address: "[::1]:48723", Up: true},
			},
			CACertPath: "",
			CAKeyPath:  "",
		},
		mitmErr: nil,
	}
}

// TestRenderLinesEmitsOneRawFactPerLine pins the output contract shared by the
// one-shot print and each terminal frame: raw name value lines a shell tool
// can cut on, with the feeder freshness and listener state present.
func TestRenderLinesEmitsOneRawFactPerLine(t *testing.T) {
	t.Parallel()

	body := lmstatus.Dump(buildSnapshot(testSnapshot(), "test"))

	for _, want := range []string{
		"daemon.responding true",
		"supervisor.pid 321",
		"worker.pids 654",
		"adapter.openai.address [::1]:21434",
		"adapter.cursor.address [::1]:21435",
		"semantic_freshness.manifest 2900 conversations",
		"semantic_freshness.needed 3 conversations",
		"semantic_freshness.pending 3 conversations",
		"mitm.claude-code.ipv6.address [::1]:48723",
		"mitm.claude-code.ipv6.up true",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("rendered status lacks %q:\n%s", want, body)
		}
	}
}

// TestRenderLinesShowsSectionErrorsWithoutHidingOthers proves a dead surface
// renders as an error line while the sections that answered stay present, so a
// stopped engine never blanks the whole status.
func TestRenderLinesShowsSectionErrorsWithoutHidingOthers(t *testing.T) {
	t.Parallel()

	snapshot := testSnapshot()
	snapshot.freshnessErr = errors.New("engine unavailable")
	body := lmstatus.Dump(buildSnapshot(snapshot, "test"))
	if !strings.Contains(body, "semantic_freshness.error engine unavailable") {
		t.Fatalf("rendered status lacks the freshness error line:\n%s", body)
	}

	if !strings.Contains(body, "daemon.responding true") {
		t.Fatalf("a freshness error hid the daemon section:\n%s", body)
	}
}
