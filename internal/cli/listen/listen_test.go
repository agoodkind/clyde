package listen

import (
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/mitm/capture"
)

func TestSummaryLimitsTerminalOutput(t *testing.T) {
	for _, test := range []struct {
		mode   daemon.ListenerMode
		client string
		want   string
	}{
		{daemon.ListenerAdapter, "adapter.ingress", "ingress  POST  /v1/responses"},
		{daemon.ListenerAdapter, "adapter.codex", "egress  POST  example.com"},
		{daemon.ListenerMITM, "cli.codex", "mitm  POST  example.com"},
	} {
		t.Run(
			test.client,
			func(t *testing.T) {
				var output strings.Builder
				writeSummary(
					&output,
					test.mode,
					capture.Summary{
						ID:        42,
						Timestamp: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
						Client:    test.client,
						Method:    "POST\r",
						Host:      "user@example.com?private=example@private",
						Path:      "/v1/responses\n\x1b?private=example",
						Status:    200,
						Duration:  10 * time.Millisecond,
					},
				)

				want := "12:00:00Z  #42  " + test.want + "  200  10 ms\n"
				if output.String() != want {
					t.Fatalf("summary = %q, want %q", output.String(), want)
				}
			},
		)
	}
}
