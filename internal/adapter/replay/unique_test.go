package replay_test

import (
	"path/filepath"
	"testing"

	"goodkind.io/clyde/internal/adapter/replay"
)

func TestUniqueReplyIDsRejectsAmbiguousStepsAcrossReopens(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "replay.db")
	store := replay.Store{Path: path}

	for _, ref := range []replay.Reference{
		{ConversationID: "one", ReplyID: "3"},
		{ConversationID: "two", ReplyID: "4"},
		{ConversationID: "two", ReplyID: "6"},
		{ConversationID: "unrelated", ReplyID: "7"},
	} {
		record := replay.Record{
			Reference:     ref,
			Provider:      "fixture",
			Digest:        "d",
			VisibleDigest: "d",
		}
		if err := store.Save(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}

	reopened := replay.Store{Path: path}
	replies, err := reopened.UniqueReplyIDs(t.Context(), []string{"missing", "one", "two"})
	if err != nil {
		t.Fatal(err)
	}

	if len(replies) != 1 || replies["one"] != "3" {
		t.Fatalf("expected only the unique reply, got %v", replies)
	}
}
