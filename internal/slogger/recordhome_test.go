package slogger

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupStoresEachRecordInOneFile(t *testing.T) {
	const message = "adapter.request.probe"

	disabled := false
	debug := slog.LevelDebug
	warn := slog.LevelWarn
	concern := ConcernAdapterChatDispatch

	for name, test := range map[string]struct {
		level       slog.Level
		policy      *ConcernPolicy
		kept        []string
		noProcess   bool
		wantProcess int
		wantConcern int
	}{
		"concern":                   {wantConcern: 1},
		"message that metrics read": {kept: []string{message}, wantProcess: 1},
		"disabled concern": {
			policy:      &ConcernPolicy{Enabled: &disabled},
			wantProcess: 1,
		},
		"concern accepts only warnings": {
			policy:      &ConcernPolicy{Level: &warn},
			wantProcess: 1,
		},
		"concern accepts debug": {
			level:       slog.LevelDebug,
			policy:      &ConcernPolicy{Level: &debug},
			kept:        []string{message},
			wantConcern: 1,
		},
		"disabled process log": {
			kept:        []string{message},
			noProcess:   true,
			wantConcern: 1,
		},
	} {
		for _, bound := range []bool{false, true} {
			t.Run(
				name,
				func(t *testing.T) {
					root := t.TempDir()
					policy := testSetupPolicy(root)
					policy.ProcessMessages = test.kept
					policy.ProcessSink.Enabled = !test.noProcess
					if test.policy != nil {
						policy.ConcernPolicies = map[string]ConcernPolicy{concern: *test.policy}
					}

					previous := slog.Default()
					defer slog.SetDefault(previous)
					closer, err := SetupWithPolicy(policy)
					if err != nil {
						t.Fatal(err)
					}

					logger := slog.Default()
					if bound {
						logger = logger.With("concern", concern)
						logger.Log(context.Background(), test.level, message)
					} else {
						logger.Log(context.Background(), test.level, message, "concern", concern)
					}

					if err := closer.Close(); err != nil {
						t.Fatal(err)
					}

					process := countLines(t, policy.ProcessSink.Path, message)
					stored := countLines(
						t,
						filepath.Join(policy.ConcernRoot, ConcernRelPath(concern)),
						message,
					)
					if process != test.wantProcess || stored != test.wantConcern {
						t.Errorf(
							"process log %d, concern log %d; want %d, %d",
							process,
							stored,
							test.wantProcess,
							test.wantConcern,
						)
					}
				},
			)
		}
	}
}

func countLines(t *testing.T, path string, message string) int {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	return strings.Count(string(content), message)
}
