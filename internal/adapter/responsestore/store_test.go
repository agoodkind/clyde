package responsestore_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/responsestore"
)

func TestResponsesPersistAcrossStoreInstancesAndExpire(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	directory := t.TempDir()
	writer := responsestore.Store{Dir: directory}
	item := responsestore.Record{
		ID:     responsestore.IDPrefix + "fixture",
		Input:  json.RawMessage(`[{"role":"user","content":"a new request"}]`),
		Output: json.RawMessage(`{"output":[]}`),
	}
	if err := writer.Save(t.Context(), item, start); err != nil {
		t.Fatal(err)
	}

	reader := responsestore.Store{Dir: directory}
	nearExpiry := start.Add(responsestore.Retention - time.Second)
	found, err := reader.Read(t.Context(), item.ID, nearExpiry)
	if err != nil || string(found.Input) != string(item.Input) ||
		string(found.Output) != string(item.Output) {
		t.Fatalf("read after reopening = %+v, %v", found, err)
	}

	expiry := start.Add(responsestore.Retention)
	if _, err := reader.Read(t.Context(), item.ID, expiry); !errors.Is(
		err,
		responsestore.ErrNotFound,
	) {
		t.Fatalf("read expired response returned %v", err)
	}
}
