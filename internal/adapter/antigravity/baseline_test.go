package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"goodkind.io/clyde/internal/mitm"
)

type fakeAntigravityBaselineStore struct {
	updatedAt int64
	raw       json.RawMessage
	found     bool
	readCount int
}

func (store *fakeAntigravityBaselineStore) CurrentBaseline(
	_ context.Context,
	_ string,
) (json.RawMessage, bool, error) {
	store.readCount++

	return store.raw, store.found, nil
}

func (store *fakeAntigravityBaselineStore) CurrentBaselineUpdatedAt(
	_ context.Context,
	_ string,
) (int64, error) {
	return store.updatedAt, nil
}

func makeAntigravitySnapshotJSON(t *testing.T, headers []mitm.Header) json.RawMessage {
	t.Helper()
	snap := mitm.Snapshot{
		Upstream: mitm.Upstream{Name: "antigravity", Version: "seed-1", RecordCount: 1},
		Flavors: []mitm.FlavorShape{
			{
				Slug: "antigravity-1234abcd",
				Signature: mitm.Signature{
					UserAgent: "antigravity/hub/2.42.0 (aidev_client; os_type=darwin; arch=arm64)",
					BodyKeys:  []string{"model", "project", "request"},
				},
				Headers: headers,
				Body: mitm.Body{
					BodyType: "object",
					Fields: []mitm.Field{
						{Name: "model", Presence: mitm.HeaderPresenceRequired},
						{Name: "project", Presence: mitm.HeaderPresenceRequired},
					},
				},
			},
		},
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func TestWireBaselineLoaderProjectsAndCachesIdentity(t *testing.T) {
	raw := makeAntigravitySnapshotJSON(
		t,
		[]mitm.Header{
			{
				Name:           "user-agent",
				Classification: mitm.HeaderClassConstant,
				ObservedValues: []string{
					"antigravity/hub/2.45.0 (aidev_client; os_type=darwin; arch=arm64)",
				},
			},
			{
				Name:           "x-goog-api-client",
				Classification: mitm.HeaderClassConstant,
				ObservedValues: []string{"gl-go/1.26.2"},
			},
			{
				Name:           "client-metadata",
				Classification: mitm.HeaderClassConstant,
				ObservedValues: []string{`{"ideType":"ANTIGRAVITY"}`},
			},
			{
				Name:           "x-goog-user-project",
				Classification: mitm.HeaderClassConstant,
				ObservedValues: []string{"dedicated-gcp-proj"},
			},
		},
	)

	store := &fakeAntigravityBaselineStore{updatedAt: 100, raw: raw, found: true}
	loader := NewWireBaselineLoader()

	first, err := loader.Load(context.Background(), store)
	if err != nil {
		t.Fatalf("Load #1: %v", err)
	}

	if first.GoogAPIClient != "gl-go/1.26.2" || first.GoogUserProject != "dedicated-gcp-proj" ||
		first.ClientMetadata != `{"ideType":"ANTIGRAVITY"}` {
		t.Fatalf("projected identity = %+v", first)
	}

	second, err := loader.Load(context.Background(), store)
	if err != nil || second.Slug != first.Slug {
		t.Fatalf("Load #2 = %+v, %v", second, err)
	}

	if store.readCount != 1 {
		t.Fatalf("store reads = %d, want 1 cached read", store.readCount)
	}

	store.updatedAt = 200
	if _, err := loader.Load(context.Background(), store); err != nil {
		t.Fatalf("Load #3 after timestamp bump: %v", err)
	}

	if store.readCount != 2 {
		t.Fatalf("store reads after bump = %d, want 2", store.readCount)
	}
}

func TestWireBaselineLoaderMissingStoreOrBaselineReturnsSentinel(t *testing.T) {
	loader := NewWireBaselineLoader()
	if _, err := loader.Load(context.Background(), nil); !errors.Is(
		err,
		ErrAntigravityBaselineMissing,
	) {
		t.Fatalf("Load(nil) = %v, want ErrAntigravityBaselineMissing", err)
	}

	emptyStore := &fakeAntigravityBaselineStore{updatedAt: 0, found: false}
	if _, err := loader.Load(context.Background(), emptyStore); !errors.Is(
		err,
		ErrAntigravityBaselineMissing,
	) {
		t.Fatalf("Load(empty) = %v, want ErrAntigravityBaselineMissing", err)
	}
}

func TestMergeWireIdentityHeadersVersionPrecedenceAndSharedConsumerPool(t *testing.T) {
	identity := WireIdentity{
		UserAgent:       "antigravity/hub/2.42.0 (aidev_client; os_type=darwin; arch=arm64)",
		GoogAPIClient:   "gl-go/1.26.2",
		ClientMetadata:  `{"ideType":"ANTIGRAVITY"}`,
		GoogUserProject: "my-gcp-project",
	}

	sharedHeaders := mergeWireIdentityHeaders(identity, "2.50.0", "aicode-consumers")
	if sharedHeaders.Get("User-Agent") != ClientUserAgent("2.50.0") {
		t.Fatalf("User-Agent = %q, want newer manifest 2.50.0", sharedHeaders.Get("User-Agent"))
	}

	if sharedHeaders.Get("X-Goog-Api-Client") != "gl-go/1.26.2" {
		t.Fatalf(
			"X-Goog-Api-Client = %q, want gl-go/1.26.2",
			sharedHeaders.Get("X-Goog-Api-Client"),
		)
	}

	if sharedHeaders.Get("X-Goog-User-Project") != "" {
		t.Fatalf(
			"X-Goog-User-Project = %q, want empty on aicode-consumers",
			sharedHeaders.Get("X-Goog-User-Project"),
		)
	}

	newerBaseline := identity
	newerBaseline.UserAgent = "antigravity/hub/2.55.0 (aidev_client; os_type=darwin; arch=arm64)"
	dedicatedHeaders := mergeWireIdentityHeaders(newerBaseline, "2.50.0", "my-gcp-project")
	if dedicatedHeaders.Get("User-Agent") != newerBaseline.UserAgent {
		t.Fatalf("User-Agent = %q, want newer baseline 2.55.0", dedicatedHeaders.Get("User-Agent"))
	}

	if dedicatedHeaders.Get("X-Goog-User-Project") != "my-gcp-project" {
		t.Fatalf(
			"X-Goog-User-Project = %q, want my-gcp-project",
			dedicatedHeaders.Get("X-Goog-User-Project"),
		)
	}
}
