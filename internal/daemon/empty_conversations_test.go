package daemon

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"testing/synctest"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/transcript"
)

func runEmptyStorePass(
	t *testing.T,
	index conversationSemanticIndex,
	client conversationSemanticClient,
	change func(*emptyConversationStore),
) *conversationSemanticSyncWorker {
	t.Helper()

	worker := newConversationSemanticSyncWorker(
		index,
		staticSemanticSyncClient(client),
		"collection-test",
		semanticTestLogger(),
		semanticTestContentKinds(),
	)
	worker.emptyStore = newEmptyConversationStore("collection-test", semanticTestContentKinds())
	if worker.emptyStore == nil {
		t.Fatal("the test executable has no build hash")
	}

	change(worker.emptyStore)
	worker.loadEmptyDelivered(t.Context())

	if err := worker.runPass(t.Context()); err != nil {
		t.Fatal(err)
	}

	return worker
}

func TestRestartedWorkerSkipsKnownEmptyConversation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	const conversationID = "claude:empty"

	index := &fakeConversationSemanticIndex{
		records: []conversation.StampedRecord{
			{Record: semanticTestRecord(conversationID), Stamp: semanticTestStamp(10, 200)},
		},
		messagesByID: map[string][]transcript.Message{conversationID: {}},
	}
	unchanged := func(*emptyConversationStore) {}
	client := &fakeConversationSemanticClient{needed: []string{conversationID}}
	worker := runEmptyStorePass(t, index, client, unchanged)

	if len(index.loadOptions) != 1 {
		t.Fatalf("first start loads = %d, want 1", len(index.loadOptions))
	}

	path := worker.emptyStore.path
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}

	client = &fakeConversationSemanticClient{}
	worker = runEmptyStorePass(t, index, client, unchanged)

	if len(client.syncCalls) != 1 || len(client.syncCalls[0].Manifest) != 0 {
		t.Fatalf("manifest after restart = %+v, want one empty manifest", client.syncCalls)
	}

	// A pass without a change must not write the file again.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	if err := worker.runPass(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("an unchanged pass wrote the file: %v", err)
	}
}

func TestRestartedWorkerOffersEmptyConversationAgain(t *testing.T) {
	const conversationID = "claude:empty"

	for name, change := range map[string]struct {
		store func(*emptyConversationStore)
		size  int64
	}{
		"other build": {
			store: func(store *emptyConversationStore) { store.buildRevision = "other" },
			size:  10,
		},
		"other content kinds": {
			store: func(store *emptyConversationStore) { store.contentKinds = "chat" },
			size:  10,
		},
		"grown transcript": {store: func(*emptyConversationStore) {}, size: 11},
	} {
		t.Run(
			name,
			func(t *testing.T) {
				t.Setenv("XDG_STATE_HOME", t.TempDir())

				index := &fakeConversationSemanticIndex{
					records: []conversation.StampedRecord{
						{
							Record: semanticTestRecord(conversationID),
							Stamp:  semanticTestStamp(10, 200),
						},
					},
					messagesByID: map[string][]transcript.Message{conversationID: {}},
				}
				client := &fakeConversationSemanticClient{needed: []string{conversationID}}
				runEmptyStorePass(t, index, client, func(*emptyConversationStore) {})

				index.records[0].Stamp.Size = change.size
				client = &fakeConversationSemanticClient{}
				runEmptyStorePass(t, index, client, change.store)

				if len(client.syncCalls) != 1 || len(client.syncCalls[0].Manifest) != 1 {
					t.Fatalf("manifest = %+v, want the conversation", client.syncCalls)
				}
			},
		)
	}
}

// pairedLoadIndex completes a load only while a second load is in progress.
type pairedLoadIndex struct {
	*fakeConversationSemanticIndex
	partner chan struct{}
}

func (index *pairedLoadIndex) LoadMessagesWithOptions(
	record conversation.Record,
	opts conversation.LoadOptions,
) ([]transcript.Message, error) {
	select {
	case index.partner <- struct{}{}:
	case <-index.partner:
	}

	return index.fakeConversationSemanticIndex.LoadMessagesWithOptions(record, opts)
}

func TestLaterPrefetchRoundsLoadInParallel(t *testing.T) {
	const (
		conversations = 8
		roundSize     = 2
		processors    = 4
	)

	previous := runtime.GOMAXPROCS(processors)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })

	texts := make(map[string]string, conversations)
	needed := make([]string, 0, conversations)

	for i := range conversations {
		conversationID := fmt.Sprintf("codex:%d", i)
		texts[conversationID] = ""
		needed = append(needed, conversationID)
	}

	fake := semanticTestIndexWithTexts(texts)
	for i := range fake.records {
		fake.records[i].Stamp.Size = conversationSemanticBatchBytes / roundSize
	}

	// The bubble reports a deadlock when a round loads serially.
	synctest.Test(
		t,
		func(t *testing.T) {
			worker := newConversationSemanticSyncWorker(
				&pairedLoadIndex{fakeConversationSemanticIndex: fake, partner: make(chan struct{})},
				staticSemanticSyncClient(&fakeConversationSemanticClient{needed: needed}),
				"collection-test",
				semanticTestLogger(),
				semanticTestContentKinds(),
			)
			if err := worker.runPass(t.Context()); err != nil {
				t.Fatal(err)
			}

			if len(
				fake.loadOptions,
			) != conversations || len(worker.emptyDelivered) != conversations {
				t.Fatalf(
					"loads = %d and empty conversations = %d, want %d each",
					len(fake.loadOptions),
					len(worker.emptyDelivered),
					conversations,
				)
			}
		},
	)
}
