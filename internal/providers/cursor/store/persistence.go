package cursorstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"goodkind.io/clyde/internal/clock"
)

const (
	stockFilename      = "cursor-composer-stocks.json"
	stockDirectoryMode = os.FileMode(0o755)
	stockTempPattern   = ".cursor-composer-stocks-*.tmp"
	// stockFormatVersion covers the file layout and every input of a selector
	// digest and a stock revision. Increase it when one of them changes. A new
	// number makes Clyde scan every chat again.
	stockFormatVersion = 1
	// stockSaveInterval limits the writes during normal use. An older file is
	// correct, because a start reads each chat with a different selector again.
	stockSaveInterval = time.Hour
	// stockSaveComposers is the number of read chats that justifies an earlier
	// write.
	stockSaveComposers = 32
)

var errStockFileVersion = errors.New("unsupported cursor stock file version")

// savedComposer is the stock of one chat and the selector of the rows that the
// stock describes.
type savedComposer struct {
	Selector   []byte `json:"selector"`
	StoredRows int64  `json:"stored_rows"`
	Revision   int64  `json:"revision"`
	HasContent bool   `json:"has_content"`
	Conclusive bool   `json:"conclusive"`
}

// savedStocks maps a composer ID to its saved stock.
type savedStocks map[string]savedComposer

type stockDocument struct {
	Version int `json:"version"`
	// Stores maps the path of a global database to its chats.
	Stores map[string]savedStocks `json:"stores"`
}

// stockFile keeps the chat stocks across process starts. An empty path turns
// it off. Several goroutines can use one stockFile.
type stockFile struct {
	mu      sync.Mutex
	path    string
	loaded  bool
	stores  map[string]savedStocks
	savedAt map[string]time.Time
}

func newStockFile() *stockFile {
	return &stockFile{
		mu:      sync.Mutex{},
		path:    "",
		loaded:  false,
		stores:  nil,
		savedAt: nil,
	}
}

// StockFilePath returns the file for the chat stocks in a cache folder.
//
// Clyde can derive the file again from the Cursor database.
//
// Result for the folder "/home/user/.cache/clyde":
//
//	"/home/user/.cache/clyde/cursor-composer-stocks.json"
func StockFilePath(cacheDirectory string) string {
	return filepath.Join(cacheDirectory, stockFilename)
}

// KeepStocks makes discovery reuse the chat stocks of an earlier process.
//
// The daemon sets the path before its first discovery. Without a path,
// discovery neither reads nor writes a file.
//
// Example path:
//
//	"/home/user/.cache/clyde/cursor-composer-stocks.json"
func KeepStocks(path string) {
	sharedDiscovery.stocks.keep(path)
}

func (file *stockFile) keep(path string) {
	file.mu.Lock()
	defer file.mu.Unlock()

	file.path = path
	file.loaded = false
	file.stores = nil
	file.savedAt = nil
}

// read returns the saved stocks and selectors of one database. Both are empty
// when no usable file exists.
func (file *stockFile) read(
	ctx context.Context,
	databasePath string,
) (map[string]ComposerBubbleStock, map[string]composerBubbleSelector) {
	file.mu.Lock()
	defer file.mu.Unlock()

	file.load(ctx)

	saved := file.stores[databasePath]
	stocks := make(map[string]ComposerBubbleStock, len(saved))
	selectors := make(map[string]composerBubbleSelector, len(saved))

	for composerID, composer := range saved {
		if len(composer.Selector) != sha256.Size {
			continue
		}

		stocks[composerID] = ComposerBubbleStock{
			StoredRows: composer.StoredRows,
			Revision:   composer.Revision,
			HasContent: composer.HasContent,
			Conclusive: composer.Conclusive,
		}
		selectors[composerID] = composerBubbleSelector{
			digest:     [sha256.Size]byte(composer.Selector),
			storedRows: composer.StoredRows,
		}
	}

	return stocks, selectors
}

// load reads the file once. The caller must lock file.mu.
func (file *stockFile) load(ctx context.Context) {
	if file.loaded || file.path == "" {
		return
	}

	file.loaded = true
	file.stores = make(map[string]savedStocks)
	file.savedAt = make(map[string]time.Time)

	content, err := os.ReadFile(file.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}

	var document stockDocument
	if err == nil {
		err = json.Unmarshal(content, &document)
	}

	if err == nil && document.Version != stockFormatVersion {
		err = fmt.Errorf("%w: %d", errStockFileVersion, document.Version)
	}

	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.store.stock_file_read_failed",
			"concern",
			concern,
			"path",
			file.path,
			"err",
			err,
		)

		return
	}

	if document.Stores != nil {
		file.stores = document.Stores
	}
}

// save writes the stocks of one database after a refresh that read projected
// chats. It skips the write when few chats changed since a recent write. It
// always writes when a chat has a new revision and an equal selector, because
// a later start could not detect that change. A failed write produces a log
// entry, and the next refresh tries again.
func (file *stockFile) save(
	ctx context.Context,
	databasePath string,
	projected int,
	stocks map[string]ComposerBubbleStock,
	selectors map[string]composerBubbleSelector,
) {
	file.mu.Lock()
	defer file.mu.Unlock()

	if file.path == "" || projected == 0 {
		return
	}

	file.load(ctx)

	composers := make(savedStocks, len(stocks))
	prior := file.stores[databasePath]
	misleading := false

	for composerID, stock := range stocks {
		selector, found := selectors[composerID]
		if !found || selector.storedRows != stock.StoredRows {
			continue
		}

		composer := savedComposer{
			Selector:   selector.digest[:],
			StoredRows: stock.StoredRows,
			Revision:   stock.Revision,
			HasContent: stock.HasContent,
			Conclusive: stock.Conclusive,
		}
		composers[composerID] = composer

		saved, found := prior[composerID]
		misleading = misleading || found && saved.Revision != composer.Revision &&
			bytes.Equal(saved.Selector, composer.Selector)
	}

	now := clock.Now()
	savedAt, saved := file.savedAt[databasePath]
	recent := saved && now.Sub(savedAt) < stockSaveInterval
	if recent && projected < stockSaveComposers && !misleading {
		return
	}

	file.stores[databasePath] = composers

	if file.write(ctx) {
		file.savedAt[databasePath] = now
	}
}

// write replaces the file in one step and reports whether it succeeded. A
// reader sees the old or the new content. It does not sync, because a lost file
// only causes a new scan.
func (file *stockFile) write(ctx context.Context) bool {
	directory := filepath.Dir(file.path)
	err := os.MkdirAll(directory, stockDirectoryMode)

	var content []byte
	if err == nil {
		content, err = json.Marshal(stockDocument{
			Version: stockFormatVersion,
			Stores:  file.stores,
		})
	}

	var temporary *os.File
	if err == nil {
		temporary, err = os.CreateTemp(directory, stockTempPattern)
	}

	if err == nil {
		_, writeErr := temporary.Write(content)
		err = errors.Join(writeErr, temporary.Close())
		if err == nil {
			err = os.Rename(temporary.Name(), file.path)
		}

		if err != nil {
			err = errors.Join(err, os.Remove(temporary.Name()))
		}
	}

	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.cursor.store.stock_file_write_failed",
			"concern",
			concern,
			"path",
			file.path,
			"err",
			err,
		)

		return false
	}

	return true
}
