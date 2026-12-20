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

func makeAntigravityMultiFlavorSnapshotJSON(
	t *testing.T,
	flavors []mitm.FlavorShape,
) json.RawMessage {
	t.Helper()
	snap := mitm.Snapshot{
		Upstream: mitm.Upstream{Name: "antigravity", Version: "live-1", RecordCount: 10},
		Flavors:  flavors,
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func TestWireBaselineLoaderPrefersCLIFlavorOverHubSeedAndPreservesUserAgent(t *testing.T) {
	cliUA := "antigravity/cli/1.6.1 " +
		"(aidev_client; os_type=darwin; arch=arm64; cl=1048171266; auth_method=consumer)"
	hubUA := "antigravity/hub/2.42.0 (aidev_client; os_type=darwin; arch=arm64)"

	raw := makeAntigravityMultiFlavorSnapshotJSON(
		t,
		[]mitm.FlavorShape{
			{
				Slug:        "antigravity-hub-seed",
				RecordCount: 25,
				Signature: mitm.Signature{
					UserAgent: hubUA,
					BodyKeys:  []string{"model", "project", "request"},
				},
				Headers: []mitm.Header{
					{
						Name:           "user-agent",
						Classification: mitm.HeaderClassConstant,
						ObservedValues: []string{hubUA},
					},
				},
			},
			{
				Slug:        "antigravity-cli-live",
				RecordCount: 3,
				Signature: mitm.Signature{
					UserAgent: cliUA,
					BodyKeys:  []string{"model", "project", "request"},
				},
				Headers: []mitm.Header{
					{
						Name:           "user-agent",
						Classification: mitm.HeaderClassConstant,
						ObservedValues: []string{cliUA},
					},
				},
			},
		},
	)

	store := &fakeAntigravityBaselineStore{updatedAt: 300, raw: raw, found: true}
	loader := NewWireBaselineLoader()

	identity, err := loader.Load(context.Background(), store)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if identity.Slug != "antigravity-cli-live" {
		t.Fatalf("Slug = %q, want antigravity-cli-live", identity.Slug)
	}

	if identity.UserAgent != cliUA {
		t.Fatalf("UserAgent = %q, want %q", identity.UserAgent, cliUA)
	}

	headers := mergeWireIdentityHeaders(identity, "2.50.0", "aicode-consumers")
	if headers.Get("User-Agent") != cliUA {
		t.Fatalf("merged User-Agent = %q, want %q", headers.Get("User-Agent"), cliUA)
	}
}

func TestUserAgentHeaderValueSelectsBestEnumAndRejectsFree(t *testing.T) {
	cliV160 := "antigravity/cli/1.6.0 " +
		"(aidev_client; os_type=darwin; arch=arm64; cl=1048171200; auth_method=consumer)"
	cliV161OlderCL := "antigravity/cli/1.6.1 " +
		"(aidev_client; os_type=darwin; arch=arm64; cl=1048171265; auth_method=consumer)"
	cliV161NewerCL := "antigravity/cli/1.6.1 " +
		"(aidev_client; os_type=darwin; arch=arm64; cl=1048171266; auth_method=consumer)"
	hubV299 := "antigravity/hub/2.99.0 (aidev_client; os_type=darwin; arch=arm64)"
	otherUA := "custom-client/9.9.9"

	cases := []struct {
		name   string
		header mitm.Header
		want   string
	}{
		{
			name: "enum prefers newer cli version",
			header: mitm.Header{
				Name:           "User-Agent",
				Classification: mitm.HeaderClassEnum,
				ObservedValues: []string{cliV161OlderCL, cliV160},
			},
			want: cliV161OlderCL,
		},
		{
			name: "enum breaks version tie by lexicographical cl value",
			header: mitm.Header{
				Name:           "user-agent",
				Classification: mitm.HeaderClassEnum,
				ObservedValues: []string{cliV161OlderCL, cliV161NewerCL},
			},
			want: cliV161NewerCL,
		},
		{
			name: "enum prefers cli over newer hub and other prefixes",
			header: mitm.Header{
				Name:           "user-agent",
				Classification: mitm.HeaderClassEnum,
				ObservedValues: []string{otherUA, hubV299, cliV160},
			},
			want: cliV160,
		},
		{
			name: "enum picks higher hub version when no cli exists",
			header: mitm.Header{
				Name:           "user-agent",
				Classification: mitm.HeaderClassEnum,
				ObservedValues: []string{
					"antigravity/hub/2.42.0 (aidev_client)",
					hubV299,
				},
			},
			want: hubV299,
		},
		{
			name: "free header returns empty",
			header: mitm.Header{
				Name:           "user-agent",
				Classification: mitm.HeaderClassFree,
				ObservedValues: []string{cliV161NewerCL},
			},
			want: "",
		},
		{
			name: "constant header with multiple values returns empty",
			header: mitm.Header{
				Name:           "user-agent",
				Classification: mitm.HeaderClassConstant,
				ObservedValues: []string{cliV160, cliV161OlderCL},
			},
			want: "",
		},
		{
			name: "enum with only blank values returns empty",
			header: mitm.Header{
				Name:           "user-agent",
				Classification: mitm.HeaderClassEnum,
				ObservedValues: []string{"", "   "},
			},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				shape := mitm.FlavorShape{Headers: []mitm.Header{tc.header}}
				got := userAgentHeaderValue(shape)
				if got != tc.want {
					t.Fatalf("userAgentHeaderValue() = %q, want %q", got, tc.want)
				}
			},
		)
	}
}

func TestWireBaselineLoaderEnumCLIUserAgentDoesNotFallbackToHub(t *testing.T) {
	cliV160 := "antigravity/cli/1.6.0 " +
		"(aidev_client; os_type=darwin; arch=arm64; cl=1048171200; auth_method=consumer)"
	cliV161 := "antigravity/cli/1.6.1 " +
		"(aidev_client; os_type=darwin; arch=arm64; cl=1048171266; auth_method=consumer)"

	raw := makeAntigravityMultiFlavorSnapshotJSON(
		t,
		[]mitm.FlavorShape{
			{
				Slug:        "antigravity-cli-window",
				RecordCount: 8,
				Signature:   mitm.Signature{UserAgent: cliV160},
				Headers: []mitm.Header{
					{
						Name:           "user-agent",
						Classification: mitm.HeaderClassEnum,
						ObservedValues: []string{cliV160, cliV161},
					},
				},
			},
		},
	)

	store := &fakeAntigravityBaselineStore{updatedAt: 400, raw: raw, found: true}
	loader := NewWireBaselineLoader()

	identity, err := loader.Load(context.Background(), store)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if identity.UserAgent != cliV161 {
		t.Fatalf("UserAgent = %q, want %q", identity.UserAgent, cliV161)
	}

	headers := mergeWireIdentityHeaders(identity, "2.50.0", "aicode-consumers")
	if headers.Get("User-Agent") != cliV161 {
		t.Fatalf("merged User-Agent = %q, want %q", headers.Get("User-Agent"), cliV161)
	}
}

func TestSelectAntigravityFlavorCLITieBreakingAndFallbacks(t *testing.T) {
	cliV160 := "antigravity/cli/1.6.0 (aidev_client; cl=100)"
	cliV161LowCL := "antigravity/cli/1.6.1 (aidev_client; cl=101)"
	cliV161HighCL := "antigravity/cli/1.6.1 (aidev_client; cl=102)"

	cases := []struct {
		name    string
		flavors []mitm.FlavorShape
		want    string
		wantOK  bool
	}{
		{
			name:    "empty returns false",
			flavors: nil,
			want:    "",
			wantOK:  false,
		},
		{
			name: "higher cli version wins over higher record count",
			flavors: []mitm.FlavorShape{
				{
					Slug:        "antigravity-v160",
					RecordCount: 50,
					Signature:   mitm.Signature{UserAgent: cliV160},
				},
				{
					Slug:        "antigravity-v161",
					RecordCount: 1,
					Signature:   mitm.Signature{UserAgent: cliV161LowCL},
				},
			},
			want:   "antigravity-v161",
			wantOK: true,
		},
		{
			name: "same cli version breaks tie by higher record count",
			flavors: []mitm.FlavorShape{
				{
					Slug:        "antigravity-fewer",
					RecordCount: 2,
					Signature:   mitm.Signature{UserAgent: cliV161HighCL},
				},
				{
					Slug:        "antigravity-more",
					RecordCount: 7,
					Signature:   mitm.Signature{UserAgent: cliV161LowCL},
				},
			},
			want:   "antigravity-more",
			wantOK: true,
		},
		{
			name: "same cli version and record count breaks tie lexicographically",
			flavors: []mitm.FlavorShape{
				{
					Slug:        "antigravity-low-cl",
					RecordCount: 4,
					Signature:   mitm.Signature{UserAgent: cliV161LowCL},
				},
				{
					Slug:        "antigravity-high-cl",
					RecordCount: 4,
					Signature:   mitm.Signature{UserAgent: cliV161HighCL},
				},
			},
			want:   "antigravity-high-cl",
			wantOK: true,
		},
		{
			name: "falls back to signature user agent when header is empty",
			flavors: []mitm.FlavorShape{
				{
					Slug:      "antigravity-hub",
					Signature: mitm.Signature{UserAgent: "antigravity/hub/2.42.0 (aidev_client)"},
				},
				{
					Slug:      "other-cli-sig",
					Signature: mitm.Signature{UserAgent: cliV161LowCL},
					Headers: []mitm.Header{
						{
							Name:           "user-agent",
							Classification: mitm.HeaderClassFree,
							ObservedValues: []string{cliV161LowCL},
						},
					},
				},
			},
			want:   "other-cli-sig",
			wantOK: true,
		},
		{
			name: "hub only falls back to first antigravity slug",
			flavors: []mitm.FlavorShape{
				{
					Slug:      "other-flavor",
					Signature: mitm.Signature{UserAgent: "other/1.0"},
				},
				{
					Slug:      "antigravity-hub-1",
					Signature: mitm.Signature{UserAgent: "antigravity/hub/2.42.0 (aidev_client)"},
				},
				{
					Slug:      "antigravity-hub-2",
					Signature: mitm.Signature{UserAgent: "antigravity/hub/2.45.0 (aidev_client)"},
				},
			},
			want:   "antigravity-hub-1",
			wantOK: true,
		},
		{
			name: "single non-antigravity flavor falls back to index zero",
			flavors: []mitm.FlavorShape{
				{
					Slug:      "only-flavor",
					Signature: mitm.Signature{UserAgent: "other/1.0"},
				},
			},
			want:   "only-flavor",
			wantOK: true,
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				got, ok := selectAntigravityFlavor(tc.flavors)
				if ok != tc.wantOK {
					t.Fatalf("selectAntigravityFlavor() ok = %v, want %v", ok, tc.wantOK)
				}

				if got.Slug != tc.want {
					t.Fatalf("selectAntigravityFlavor().Slug = %q, want %q", got.Slug, tc.want)
				}
			},
		)
	}
}
