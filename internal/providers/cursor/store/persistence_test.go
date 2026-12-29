package cursorstore

import (
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const stockTestSchema = `CREATE TABLE composerHeaders(composerId TEXT, workspaceId TEXT, createdAt INTEGER, lastUpdatedAt INTEGER, isArchived INTEGER, isSubagent INTEGER, value BLOB)`

func stockTestStatements() []string {
	return []string{
		stockTestSchema,
		`INSERT INTO composerHeaders VALUES ('chat-a', 'workspace', 1, 1, 0, 0, '{"name":"A"}')`,
		`INSERT INTO composerHeaders VALUES ('chat-b', 'workspace', 1, 2, 0, 0, '{"name":"B"}')`,
		`INSERT INTO composerHeaders VALUES ('chat-c', 'workspace', 1, 3, 0, 0, '{"name":"C"}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:chat-a', '{"composerId":"chat-a","fullConversationHeadersOnly":[]}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:chat-b', '{"composerId":"chat-b","fullConversationHeadersOnly":[]}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:chat-c', '{"composerId":"chat-c","fullConversationHeadersOnly":[]}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:chat-a:1', '{"_v":3,"bubbleId":"1","type":1,"text":"one"}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:chat-b:1', '{"_v":3,"bubbleId":"1","type":1,"text":"two"}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:chat-c:1', '{"_v":3,"bubbleId":"1","type":1,"text":"six"}')`,
	}
}

// restartDiscovery removes the memory of an earlier discovery, as a process
// start does, and keeps the stock file.
func restartDiscovery(path string, databasePath string) {
	KeepStocks(path)

	sharedDiscovery.mu.Lock()
	defer sharedDiscovery.mu.Unlock()

	delete(sharedDiscovery.globals, databasePath)
}

func keepStocksForTest(t *testing.T) string {
	t.Helper()

	path := StockFilePath(filepath.Join(t.TempDir(), "cache"))
	KeepStocks(path)
	t.Cleanup(func() { KeepStocks("") })

	return path
}

func discoverStocks(t *testing.T, databasePath string) map[string]ComposerBubbleStock {
	t.Helper()

	data := ReadGlobalDiscovery(t.Context(), databasePath)
	if data.Err != nil || data.Metadata.Err != nil {
		t.Fatalf("discovery = %v, %v", data.Err, data.Metadata.Err)
	}

	return data.Stocks
}

func changeStockDatabase(t *testing.T, databasePath string, statements ...string) {
	t.Helper()

	writer, err := sql.Open("sqlite3", "file:"+databasePath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = writer.Close() }()

	for _, statement := range statements {
		if _, err := writer.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
}

// markSavedStock changes the saved revision of one chat. A later discovery
// shows whether it used the saved stock or read the chat again.
func markSavedStock(t *testing.T, path string, databasePath string, composerID string) {
	t.Helper()

	file := newStockFile()
	file.keep(path)
	file.load(t.Context())

	composer, found := file.stores[databasePath][composerID]
	if !found {
		t.Fatalf("saved stocks lack %s", composerID)
	}

	composer.Revision = markedRevision
	file.stores[databasePath][composerID] = composer

	if !file.write(t.Context()) {
		t.Fatal("write failed")
	}
}

const markedRevision = 7

func TestDiscoveryReusesSavedStocksAfterRestart(t *testing.T) {
	path := keepStocksForTest(t)
	databasePath := writeCursorTestDatabase(t, stockTestStatements())
	first := discoverStocks(t, databasePath)

	restartDiscovery(path, databasePath)

	if got := discoverStocks(t, databasePath); !maps.Equal(got, first) {
		t.Fatalf("stocks after a restart = %v, want %v", got, first)
	}

	for _, composerID := range []string{"chat-a", "chat-b", "chat-c"} {
		markSavedStock(t, path, databasePath, composerID)
	}

	changeStockDatabase(
		t,
		databasePath,
		`UPDATE cursorDiskKV SET value = '{"_v":3,"bubbleId":"1","type":1,"text":"changed"}' WHERE key = 'bubbleId:chat-b:1'`,
	)
	restartDiscovery(path, databasePath)

	got := discoverStocks(t, databasePath)
	if got["chat-a"].Revision != markedRevision {
		t.Error("discovery read an unchanged chat again")
	}

	if revision := got["chat-b"].Revision; revision == markedRevision ||
		revision == first["chat-b"].Revision {
		t.Error("discovery did not read a changed chat")
	}

	// The most recently active chat can change in place with an equal length.
	if got["chat-c"] != first["chat-c"] {
		t.Errorf("active chat = %v, want %v", got["chat-c"], first["chat-c"])
	}
}

func TestDiscoveryAfterRestartMatchesFullScan(t *testing.T) {
	path := keepStocksForTest(t)
	databasePath := writeCursorTestDatabase(t, stockTestStatements())
	discoverStocks(t, databasePath)
	changeStockDatabase(
		t,
		databasePath,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:chat-a:2', '{"_v":3,"bubbleId":"2","type":2,"text":"added"}')`,
		`DELETE FROM cursorDiskKV WHERE key = 'bubbleId:chat-b:1'`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:chat-d:1', '{"_v":3,"bubbleId":"1","type":1,"text":"new"}')`,
		`UPDATE cursorDiskKV SET value = '{"_v":3,"bubbleId":"1","type":1,"text":"ten"}' WHERE key = 'bubbleId:chat-c:1'`,
	)
	restartDiscovery(path, databasePath)
	resumed := discoverStocks(t, databasePath)

	restartDiscovery("", databasePath)

	if scanned := discoverStocks(t, databasePath); !maps.Equal(resumed, scanned) {
		t.Fatalf("stocks with a saved file = %v, full scan = %v", resumed, scanned)
	}
}

func TestStockFileKeepsEqualLengthChange(t *testing.T) {
	path := keepStocksForTest(t)
	databasePath := writeCursorTestDatabase(t, stockTestStatements())
	first := discoverStocks(t, databasePath)
	changeStockDatabase(
		t,
		databasePath,
		`UPDATE cursorDiskKV SET value = '{"_v":3,"bubbleId":"1","type":1,"text":"ten"}' WHERE key = 'bubbleId:chat-c:1'`,
	)
	changed := discoverStocks(t, databasePath)

	if changed["chat-c"] == first["chat-c"] {
		t.Fatal("discovery did not detect the change")
	}

	// Another chat becomes the active one before the restart.
	changeStockDatabase(
		t,
		databasePath,
		`UPDATE composerHeaders SET lastUpdatedAt = 9 WHERE composerId = 'chat-a'`,
	)
	restartDiscovery(path, databasePath)

	if got := discoverStocks(t, databasePath); got["chat-c"] != changed["chat-c"] {
		t.Fatalf("stock after a restart = %v, want %v", got["chat-c"], changed["chat-c"])
	}
}

func TestDiscoveryScansAfterUnusableStockFile(t *testing.T) {
	contents := map[string]string{
		"truncated":       `{"version":1,"stores":{`,
		"empty":           "",
		"another version": `{"version":0,"stores":{}}`,
		"short selector":  `{"version":1,"stores":{"DATABASE":{"chat-a":{"selector":"AAAA","stored_rows":1,"revision":7}}}}`,
	}

	for name, content := range contents {
		t.Run(
			name,
			func(t *testing.T) {
				path := keepStocksForTest(t)
				databasePath := writeCursorTestDatabase(t, stockTestStatements())
				want := discoverStocks(t, databasePath)
				content := strings.ReplaceAll(content, "DATABASE", databasePath)

				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}

				restartDiscovery(path, databasePath)

				if got := discoverStocks(t, databasePath); !maps.Equal(got, want) {
					t.Fatalf("stocks = %v, want %v", got, want)
				}

				restartDiscovery(path, databasePath)
				markSavedStock(t, path, databasePath, "chat-a")
			},
		)
	}
}

func TestDiscoveryWithoutStockPathWritesNoFile(t *testing.T) {
	path := keepStocksForTest(t)
	KeepStocks("")
	discoverStocks(t, writeCursorTestDatabase(t, stockTestStatements()))

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stock file exists: %v", err)
	}
}

// A saved stock is valid only while the inputs of its revision are unchanged.
// Increase stockFormatVersion when this test needs a new value.
func TestSavedStockInputsMatchFormatVersion(t *testing.T) {
	stocks := discoverStocks(t, writeCursorTestDatabase(t, stockTestStatements()))
	if got := stocks["chat-a"].Revision; stockFormatVersion != 1 || got != firstFormatRevision {
		t.Fatalf("version %d revision = %d", stockFormatVersion, got)
	}
}

const firstFormatRevision = 6597964323405945861
