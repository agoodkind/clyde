package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/conversation/vectorsearch"
	"goodkind.io/gklog/version"
)

const (
	conversationEmptyDirName      = "empty"
	emptyConversationsFileSuffix  = ".json"
	emptyConversationsTempPattern = ".tmp-*"
	emptyConversationsDirMode     = 0o700
	// unknownBuildHash is what version.BuildHash returns when it cannot read
	// the executable.
	unknownBuildHash = "unknown"
)

// emptyConversationsFile lists the fingerprints at which conversations
// produced zero documents. Another build or content selection can produce
// documents from equal transcripts, and the file is valid only for both.
type emptyConversationsFile struct {
	BuildRevision string            `json:"build_revision"`
	ContentKinds  string            `json:"content_kinds"`
	Fingerprints  map[string]string `json:"fingerprints"`
}

// emptyConversationStore saves the zero-document fingerprints of one
// collection in <state dir>/conversation-semantic/empty/<collection>.json.
// The checkpoint reader requires a checkpoint record in each JSON file. The
// file is therefore beside the checkpoints directory.
type emptyConversationStore struct {
	path          string
	buildRevision string
	contentKinds  string
	saved         map[string]string
}

// newEmptyConversationStore returns nil when the running build is unknown.
func newEmptyConversationStore(
	collectionID string,
	kinds conversation.ContentKindSet,
) *emptyConversationStore {
	buildHash := version.BuildHash()
	if buildHash == unknownBuildHash {
		return nil
	}

	names := make([]string, 0)

	for _, kind := range kinds.Kinds() {
		names = append(names, string(kind))
	}

	fileName := vectorsearch.CollectionName(strings.TrimSpace(collectionID)) +
		emptyConversationsFileSuffix

	return &emptyConversationStore{
		path: filepath.Join(
			config.DefaultStateDir(),
			conversationSemanticStateDirName,
			conversationEmptyDirName,
			fileName,
		),
		// The stamped revision is part of the running process. The hash alone
		// could identify an executable that replaced the file after startup.
		buildRevision: version.String() + " " + buildHash,
		contentKinds:  strings.Join(names, ","),
		saved:         make(map[string]string),
	}
}

// loadEmptyDelivered restores the zero-document fingerprints of an earlier
// daemon with an equal build. Without a usable file the worker loads each of
// these conversations once.
func (w *conversationSemanticSyncWorker) loadEmptyDelivered(ctx context.Context) {
	if w.emptyStore == nil {
		return
	}

	fingerprints, err := w.emptyStore.read(ctx)
	if err != nil {
		return
	}

	maps.Copy(w.emptyDelivered, fingerprints)
	w.emptyStore.saved = fingerprints
}

// saveEmptyDelivered writes the fingerprints when a pass changed them. After
// a failed write, the next pass writes them again.
func (w *conversationSemanticSyncWorker) saveEmptyDelivered(ctx context.Context) {
	if w.emptyStore == nil || maps.Equal(w.emptyStore.saved, w.emptyDelivered) {
		return
	}

	fingerprints := maps.Clone(w.emptyDelivered)
	if err := w.emptyStore.write(ctx, fingerprints); err != nil {
		return
	}

	w.emptyStore.saved = fingerprints
}

func (store *emptyConversationStore) read(ctx context.Context) (map[string]string, error) {
	empty := make(map[string]string)
	content, err := os.ReadFile(store.path)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}

	var file emptyConversationsFile
	if err == nil {
		err = json.Unmarshal(content, &file)
	}

	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.conversation_semantic_sync.empty_read_failed",
			"concern",
			"conversation.semantic",
			"component",
			"daemon",
			"path",
			store.path,
			"err",
			err,
		)

		return nil, fmt.Errorf("read empty conversations %s: %w", store.path, err)
	}

	if file.BuildRevision != store.buildRevision || file.ContentKinds != store.contentKinds ||
		file.Fingerprints == nil {
		return empty, nil
	}

	return file.Fingerprints, nil
}

func (store *emptyConversationStore) write(
	ctx context.Context,
	fingerprints map[string]string,
) error {
	logFailure := func(err error) error {
		slog.WarnContext(
			ctx,
			"daemon.conversation_semantic_sync.empty_write_failed",
			"concern",
			"conversation.semantic",
			"component",
			"daemon",
			"path",
			store.path,
			"err",
			err,
		)

		return err
	}

	content, err := json.Marshal(emptyConversationsFile{
		BuildRevision: store.buildRevision,
		ContentKinds:  store.contentKinds,
		Fingerprints:  fingerprints,
	})
	if err != nil {
		return logFailure(fmt.Errorf("encode empty conversations: %w", err))
	}

	directory := filepath.Dir(store.path)
	if err := os.MkdirAll(directory, emptyConversationsDirMode); err != nil {
		return logFailure(fmt.Errorf("create empty conversations directory: %w", err))
	}

	temp, err := os.CreateTemp(directory, emptyConversationsTempPattern)
	if err != nil {
		return logFailure(fmt.Errorf("create empty conversations temp file: %w", err))
	}

	tempPath := temp.Name()
	_, writeErr := temp.Write(content)
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		_ = os.Remove(tempPath)

		return logFailure(fmt.Errorf("write empty conversations temp file: %w", err))
	}

	if err := os.Rename(tempPath, store.path); err != nil {
		_ = os.Remove(tempPath)

		return logFailure(fmt.Errorf("replace empty conversations file: %w", err))
	}

	return nil
}
