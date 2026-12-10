package cursorstore

import (
	"context"
	"errors"
	"fmt"
	"iter"
)

const grokPromptKeyPrefix = "agentHost:prompt:"

var errGrokPromptMissing = errors.New("prompt refers to a missing message")

// StreamGrokPromptMessages reads a Grok Build prompt list.
//
// The iterator opens one session database in read-only mode and yields the
// referenced messages in the order Grok Build stored the prompt references.
//
// A Grok Build session has this layout:
//
//	sessions/<id>/meta.json
//	sessions/<id>/session.sqlite
func StreamGrokPromptMessages(ctx context.Context, path string) iter.Seq2[NativeMessage, error] {
	return func(yield func(NativeMessage, error) bool) {
		var empty NativeMessage

		database, err := OpenReadOnlyDatabase(ctx, path)
		if err != nil {
			yield(empty, err)

			return
		}

		defer func() { _ = database.Close() }()

		rows, err := ReadKVRowsByPrefix(ctx, database, KVTableCursorDiskKV, grokPromptKeyPrefix)
		if err != nil {
			yield(empty, fmt.Errorf("read Grok Build prompts: %w", err))

			return
		}

		seen := make(map[string]bool, len(rows))
		for index, row := range rows {
			ref := nativeReference{
				source:  NativeSourceRoot,
				archive: nativeRootArchive,
				index:   index,
				digest:  row.Value,
			}
			message, err := readNativeMessage(ctx, database, path, ref, seen)
			if err != nil {
				yield(empty, err)

				return
			}

			if message.Missing {
				readErr := fmt.Errorf("read Grok Build prompt %d: %w", index, errGrokPromptMissing)
				yield(empty, readErr)

				return
			}

			if !yield(message, nil) {
				return
			}
		}
	}
}
