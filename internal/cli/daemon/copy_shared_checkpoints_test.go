package daemon_test

import (
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/conversation/vectorsearch"
	"goodkind.io/clyde/internal/conversation/vectorsearch/checkpointtest"
	testcommand "goodkind.io/clyde/internal/testcli/command"
)

const (
	checkpointsSourceID = "checkpoints-single"
	checkpointsTargetID = "checkpoints-shared"
)

// checkpointsRoots contains temporary directories for the command.
type checkpointsRoots struct {
	home   string
	config string
	state  string
}

func (roots checkpointsRoots) checkpointDir(collectionID string) string {
	return filepath.Join(
		roots.state,
		"clyde",
		"conversation-semantic",
		"checkpoints",
		vectorsearch.CollectionName(collectionID),
	)
}

func (roots checkpointsRoots) writeConfig(t *testing.T, ingestionEnabled bool) {
	t.Helper()
	directory := filepath.Join(roots.config, "clyde")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("create %s: %v", directory, err)
	}

	content := []byte(
		"[conversation.semantic]\nbackend = \"milvus\"\nsearch_enabled = true\ningestion_enabled = " + strconv.FormatBool(
			ingestionEnabled,
		) + "\n",
	)
	if err := os.WriteFile(filepath.Join(directory, "config.toml"), content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

// writeRecord writes a fingerprint record in the daemon's JSON format under
// fileName in the collection's record directory in the temporary state directory.
func (roots checkpointsRoots) writeRecord(
	t *testing.T,
	collectionID string,
	fileName string,
	conversationID string,
	fingerprint string,
) {
	t.Helper()
	checkpointtest.WriteRecord(
		t,
		roots.checkpointDir(collectionID),
		fileName,
		conversationID,
		fingerprint,
	)
}

func (roots checkpointsRoots) run(t *testing.T) (string, error) {
	t.Helper()
	t.Setenv("HOME", roots.home)
	t.Setenv("XDG_CONFIG_HOME", roots.config)
	t.Setenv("XDG_STATE_HOME", roots.state)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(roots.home, "cache"))
	output, err := testcommand.Run(
		t.Context(),
		"conversation",
		"index",
		"copy-shared",
		"--from",
		checkpointsSourceID,
		"--to",
		checkpointsTargetID,
		"--checkpoints-only",
	)

	return string(output), err
}

func TestCopySharedCheckpointsOnlyCopiesSavedRecords(t *testing.T) {
	home := t.TempDir()
	roots := checkpointsRoots{
		home:   home,
		config: filepath.Join(home, "config"),
		state:  filepath.Join(home, "state"),
	}
	roots.writeRecord(t, checkpointsSourceID, "one.json", "codex:one", "saved-one")
	roots.writeRecord(t, checkpointsSourceID, "two.json", "codex:two", "saved-two")
	want := map[string]string{"codex:one": "saved-one", "codex:two": "saved-two"}

	roots.writeConfig(t, true)
	if output, err := roots.run(t); err == nil {
		t.Fatalf("copy-shared --checkpoints-only ran while ingestion was enabled\n%s", output)
	}

	if _, err := os.Stat(roots.checkpointDir(checkpointsTargetID)); !os.IsNotExist(err) {
		t.Fatalf("refused run created %s", roots.checkpointDir(checkpointsTargetID))
	}

	roots.writeConfig(t, false)
	output, err := roots.run(t)
	if err != nil {
		t.Fatalf("copy-shared --checkpoints-only failed: %v\n%s", err, output)
	}

	if want := "Copied 2 conversation fingerprint records."; !strings.Contains(output, want) {
		t.Fatalf("copy-shared printed %q; expected it to contain %q", output, want)
	}

	if got := checkpointtest.Records(t, roots.checkpointDir(checkpointsTargetID)); !maps.Equal(
		got,
		want,
	) {
		t.Fatalf("target stores records %v, want %v", got, want)
	}

	if got := checkpointtest.Records(t, roots.checkpointDir(checkpointsSourceID)); !maps.Equal(
		got,
		want,
	) {
		t.Fatalf("source stores records %v after the copy, want %v", got, want)
	}
}
