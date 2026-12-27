package antigravity

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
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

func TestProviderExecuteAppliesCLIBaselineHeadersGzipAndLabels(t *testing.T) {
	const (
		cliUA        = "antigravity/cli/1.6.4 (aidev_client; os_type=darwin; arch=arm64; cl=1051926885; auth_method=consumer)"
		accountTrack = "consumer"
		modelID      = "gemini-4-neon-medium"
		modelEnum    = "MODEL_PLACEHOLDER_M533"
		trajSource   = "CORTEX_TRAJECTORY_SOURCE_CLI"
		projectID    = "aicode-consumers"
		conversation = "conv-123"
		executionID  = "req-456"
	)

	var gotUserAgent string
	var gotAccountTrack string
	var gotCustomHeader string
	var gotContentEncoding string
	var gotEnvelope CodeAssistEnvelope

	server := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1internal:loadCodeAssist":
				if r.Header.Get(outboundContentEncoding) != "" {
					t.Errorf(
						"loadCodeAssist unexpectedly set Content-Encoding=%q",
						r.Header.Get(outboundContentEncoding),
					)
				}

				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"cloudaicompanionProject":"` + projectID + `"}`))
			case "/v1internal:fetchUserInfo",
				"/v1internal:retrieveUserQuotaSummary",
				"/v1internal:fetchAdminControls",
				"/v1internal:listExperiments",
				"/v1internal:writeTrajectoryAcls":
				if r.Header.Get(outboundContentEncoding) != "" {
					t.Errorf(
						"%s unexpectedly set Content-Encoding=%q",
						r.URL.Path,
						r.Header.Get(outboundContentEncoding),
					)
				}

				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			case streamGenerateContentPath:
				gotUserAgent = r.Header.Get(headerUserAgent)
				gotAccountTrack = r.Header.Get(outboundAicodeAccountTrack)
				gotCustomHeader = r.Header.Get("X-Aicode-Future-Header")
				gotContentEncoding = r.Header.Get(outboundContentEncoding)

				var reader io.Reader = r.Body
				if gotContentEncoding == contentEncodingGzip {
					gz, err := gzip.NewReader(r.Body)
					if err != nil {
						t.Fatalf("gzip.NewReader: %v", err)
					}
					defer gz.Close()

					reader = gz
				}

				raw, err := io.ReadAll(reader)
				if err != nil {
					t.Fatalf("read request body: %v", err)
				}

				if err := json.Unmarshal(raw, &gotEnvelope); err != nil {
					t.Fatalf("unmarshal envelope: %v", err)
				}

				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write(
					[]byte(
						"data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n",
					),
				)
			default:
				t.Fatalf("unexpected path %q", r.URL.Path)
			}
		}),
	)
	defer server.Close()

	snap := mitm.Snapshot{
		Upstream: mitm.Upstream{Name: "antigravity", Version: "live-1", RecordCount: 5},
		Flavors: []mitm.FlavorShape{
			{
				Slug:        "antigravity-cli",
				RecordCount: 5,
				Signature: mitm.Signature{
					UserAgent: cliUA,
					BodyKeys: []string{
						"model",
						"project",
						"request",
						"requestId",
						"requestType",
						"userAgent",
					},
				},
				Headers: []mitm.Header{
					{
						Name:           "user-agent",
						Classification: mitm.HeaderClassConstant,
						Presence:       mitm.HeaderPresenceRequired,
						ObservedValues: []string{cliUA},
					},
					{
						Name:           "x-aicode-account-track",
						Classification: mitm.HeaderClassConstant,
						Presence:       mitm.HeaderPresenceRequired,
						ObservedValues: []string{accountTrack},
					},
					{
						Name:           "x-aicode-future-header",
						Classification: mitm.HeaderClassConstant,
						Presence:       mitm.HeaderPresenceRequired,
						ObservedValues: []string{"learned-value"},
					},
					{
						Name:           "content-encoding",
						Classification: mitm.HeaderClassConstant,
						Presence:       mitm.HeaderPresenceRequired,
						ObservedValues: []string{"gzip"},
					},
				},
				Body: mitm.Body{
					BodyType: "json_object",
					Fields: []mitm.Field{
						{
							Name: "request",
							Kind: mitm.FieldKindObject,
							SubFields: []mitm.Field{
								{
									Name: "labels",
									Kind: mitm.FieldKindObject,
									SubFields: []mitm.Field{
										{Name: "cascade_id", Kind: mitm.FieldKindUnknown},
										{Name: "trajectory_source", Kind: mitm.FieldKindUnknown},
									},
								},
							},
						},
					},
				},
				FeatureVectors: []mitm.RequestFeatures{
					{
						ModelID:          modelID,
						ModelEnum:        modelEnum,
						TrajectorySource: trajSource,
					},
				},
			},
		},
	}

	rawSnap, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}

	store, err := capture.Open(t.Context(), capture.Config{Dir: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("capture.Open: %v", err)
	}

	store.StartWriter(t.Context())
	defer func() { _ = store.Close(context.Background(), "test cleanup") }()

	if err := store.PutBaseline(
		t.Context(),
		capture.BaselineChange{
			Upstream: "antigravity",
			Snapshot: rawSnap,
		},
	); err != nil {
		t.Fatalf("PutBaseline: %v", err)
	}

	backend, err := NewProvider(
		provider.Deps{
			Config: config.AdapterConfig{
				Antigravity: config.AdapterAntigravity{
					BaseURL: server.URL,
					Project: projectID,
				},
			},
			Auth:       staticBaselineTokenAuth("test-token"),
			HTTPClient: server.Client(),
			Now:        func() time.Time { return time.Unix(1798171044, 0) },
		},
		WithCaptureStore(store),
	)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	nonStreamHeaders, err := backend.outboundHeaders(t.Context(), projectID)
	if err != nil {
		t.Fatalf("outboundHeaders: %v", err)
	}

	if nonStreamHeaders.Get(outboundContentEncoding) != "" {
		t.Fatalf(
			"non-stream outboundHeaders unexpectedly set Content-Encoding=%q",
			nonStreamHeaders.Get(outboundContentEncoding),
		)
	}

	if nonStreamHeaders.Get(outboundAicodeAccountTrack) != accountTrack {
		t.Fatalf(
			"non-stream X-Aicode-Account-Track = %q, want %q",
			nonStreamHeaders.Get(outboundAicodeAccountTrack),
			accountTrack,
		)
	}

	req := resolver.ResolvedRequest{
		RequestID: executionID,
		Model:     modelID,
		OpenAI: openai.ChatRequest{
			Messages: []openai.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"hello"`)},
			},
		},
	}
	req.Cursor.ConversationID = conversation

	if _, err := backend.Execute(t.Context(), req, noopBaselineEventWriter{}); err != nil {
		t.Fatalf("backend.Execute: %v", err)
	}

	if gotUserAgent != cliUA {
		t.Fatalf("User-Agent = %q, want %q", gotUserAgent, cliUA)
	}

	if gotAccountTrack != accountTrack {
		t.Fatalf("X-Aicode-Account-Track = %q, want %q", gotAccountTrack, accountTrack)
	}

	if gotCustomHeader != "learned-value" {
		t.Fatalf("X-Aicode-Future-Header = %q, want learned-value", gotCustomHeader)
	}

	if gotContentEncoding != contentEncodingGzip {
		t.Fatalf("Content-Encoding = %q, want %q", gotContentEncoding, contentEncodingGzip)
	}

	labels := gotEnvelope.Request.Labels
	if labels == nil {
		t.Fatalf("envelope.Request.Labels is nil, want populated CLI labels")
	}

	wantCascadeUUID := cliUUID(conversation)
	if !isCanonicalUUID(labels.CascadeID) ||
		labels.CascadeID != wantCascadeUUID ||
		labels.RootCascadeID != wantCascadeUUID {
		t.Fatalf(
			"CascadeID/RootCascadeID = (%q, %q), want UUID %q",
			labels.CascadeID,
			labels.RootCascadeID,
			wantCascadeUUID,
		)
	}

	wantExecutionUUID := cliUUID("execution:" + wantCascadeUUID + ":1")
	if !isCanonicalUUID(labels.LastExecutionID) || labels.LastExecutionID != wantExecutionUUID {
		t.Fatalf("LastExecutionID = %q, want UUID %q", labels.LastExecutionID, wantExecutionUUID)
	}

	wantTrajectoryUUID := cliUUID("trajectory:" + conversation)
	if !isCanonicalUUID(labels.TrajectoryID) || labels.TrajectoryID != wantTrajectoryUUID {
		t.Fatalf("TrajectoryID = %q, want UUID %q", labels.TrajectoryID, wantTrajectoryUUID)
	}

	wantLabelRequestID := wantTrajectoryUUID + "-0"
	if labels.RequestID != wantLabelRequestID {
		t.Fatalf("labels.RequestID = %q, want %q", labels.RequestID, wantLabelRequestID)
	}

	if labels.LastStepIndex != "0" {
		t.Fatalf("LastStepIndex = %q, want 0", labels.LastStepIndex)
	}

	if labels.ModelEnum != modelEnum {
		t.Fatalf("ModelEnum = %q, want %q", labels.ModelEnum, modelEnum)
	}

	if labels.TrajectorySource != trajSource {
		t.Fatalf("TrajectorySource = %q, want %q", labels.TrajectorySource, trajSource)
	}

	if _, parseErr := strconv.ParseInt(gotEnvelope.Request.SessionID, 10, 64); parseErr != nil {
		t.Fatalf(
			"SessionID = %q, want signed int64 string: %v",
			gotEnvelope.Request.SessionID,
			parseErr,
		)
	}

	if labels.UsedClaude != "false" || labels.UsedClaudeConservative != "false" ||
		labels.UsedNonGeminiModel != "false" {
		t.Fatalf(
			"boolean flags = (%q, %q, %q), want all false",
			labels.UsedClaude,
			labels.UsedClaudeConservative,
			labels.UsedNonGeminiModel,
		)
	}
}

func TestProviderFetchesModelEnumAndKeepsTrajectoryStableAcrossTurns(t *testing.T) {
	const (
		cliUA        = "antigravity/cli/1.6.4 (aidev_client; os_type=darwin; arch=arm64; cl=1051926885; auth_method=consumer)"
		trajSource   = "CORTEX_TRAJECTORY_SOURCE_CLI"
		claudeModel  = "claude-sonnet-5-5-high"
		claudeEnum   = "MODEL_PLACEHOLDER_M405"
		conversation = "conv-stable-trajectory"
	)

	var (
		modelFetchCount      int
		userInfoFetchCount   int
		quotaSummaryCount    int
		adminControlsCount   int
		listExperimentsCount int
		writeACLsCount       int
		gotACLTrajectoryID   string
		envelopes            []CodeAssistEnvelope
	)

	server := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1internal:fetchUserInfo":
				userInfoFetchCount++
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			case "/v1internal:retrieveUserQuotaSummary":
				quotaSummaryCount++
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			case "/v1internal:fetchAdminControls":
				adminControlsCount++
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			case "/v1internal:listExperiments":
				listExperimentsCount++
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			case "/v1internal:writeTrajectoryAcls":
				writeACLsCount++
				var req writeTrajectoryAclsRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode writeTrajectoryAcls: %v", err)
				}

				gotACLTrajectoryID = req.TrajectoryID
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			case "/v1internal:fetchAvailableModels":
				modelFetchCount++
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(
					w,
					`{"models":{"`+claudeModel+`":{"model":"`+claudeEnum+`"}}}`,
				)
			case "/v1internal:streamGenerateContent":
				reader := io.Reader(r.Body)
				if r.Header.Get(outboundContentEncoding) == contentEncodingGzip {
					gzReader, err := gzip.NewReader(r.Body)
					if err != nil {
						t.Errorf("open gzip body: %v", err)

						return
					}
					defer gzReader.Close()

					reader = gzReader
				}

				var env CodeAssistEnvelope
				if err := json.NewDecoder(reader).Decode(&env); err != nil {
					t.Errorf("decode envelope: %v", err)

					return
				}

				envelopes = append(envelopes, env)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(
					w,
					"data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n",
				)
			default:
				t.Errorf("unexpected path %q", r.URL.Path)
			}
		}),
	)
	defer server.Close()

	snap := mitm.Snapshot{
		Upstream: mitm.Upstream{Name: "antigravity", Version: "live-1", RecordCount: 5},
		Flavors: []mitm.FlavorShape{
			{
				Slug:        "antigravity-cli",
				RecordCount: 5,
				Signature: mitm.Signature{
					UserAgent: cliUA,
					BodyKeys: []string{
						"model",
						"project",
						"request",
						"requestId",
						"requestType",
						"userAgent",
					},
				},
				Headers: []mitm.Header{
					{
						Name:           "user-agent",
						Classification: mitm.HeaderClassConstant,
						Presence:       mitm.HeaderPresenceRequired,
						ObservedValues: []string{cliUA},
					},
					{
						Name:           "content-encoding",
						Classification: mitm.HeaderClassConstant,
						Presence:       mitm.HeaderPresenceRequired,
						ObservedValues: []string{"gzip"},
					},
				},
				Body: mitm.Body{
					BodyType: "json_object",
					Fields: []mitm.Field{
						{
							Name: "request",
							Kind: mitm.FieldKindObject,
							SubFields: []mitm.Field{
								{Name: "labels", Kind: mitm.FieldKindObject},
							},
						},
					},
				},
				FeatureVectors: []mitm.RequestFeatures{
					{
						ModelID:          "gemini-4-neon-medium",
						ModelEnum:        "MODEL_PLACEHOLDER_M533",
						TrajectorySource: trajSource,
					},
				},
			},
		},
	}

	rawSnap, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}

	store, err := capture.Open(t.Context(), capture.Config{Dir: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("capture.Open: %v", err)
	}

	store.StartWriter(t.Context())
	defer func() { _ = store.Close(context.Background(), "test cleanup") }()

	if err := store.PutBaseline(
		t.Context(),
		capture.BaselineChange{
			Upstream: "antigravity",
			Snapshot: rawSnap,
		},
	); err != nil {
		t.Fatalf("PutBaseline: %v", err)
	}

	backend, err := NewProvider(
		provider.Deps{
			Config: config.AdapterConfig{
				Antigravity: config.AdapterAntigravity{
					BaseURL: server.URL,
					Project: "aicode-consumers",
				},
			},
			Auth:       staticBaselineTokenAuth("test-token"),
			HTTPClient: server.Client(),
			Now:        func() time.Time { return time.Unix(1798171044, 0) },
		},
		WithCaptureStore(store),
	)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	turn1 := resolver.ResolvedRequest{
		Model:     claudeModel,
		RequestID: "exec-turn-1",
		OpenAI: openai.ChatRequest{
			Messages: []openai.ChatMessage{{Role: "user", Content: json.RawMessage(`"turn 1"`)}},
		},
	}
	turn1.Cursor.ConversationID = conversation
	if _, err := backend.Execute(t.Context(), turn1, noopBaselineEventWriter{}); err != nil {
		t.Fatalf("Execute turn 1: %v", err)
	}

	turn2 := resolver.ResolvedRequest{
		Model:     claudeModel,
		RequestID: "exec-turn-2",
		OpenAI: openai.ChatRequest{
			Messages: []openai.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"turn 1"`)},
				{Role: "assistant", Content: json.RawMessage(`"ok"`)},
				{Role: "user", Content: json.RawMessage(`"turn 2"`)},
			},
		},
	}
	turn2.Cursor.ConversationID = conversation
	if _, err := backend.Execute(t.Context(), turn2, noopBaselineEventWriter{}); err != nil {
		t.Fatalf("Execute turn 2: %v", err)
	}

	if userInfoFetchCount != 1 {
		t.Fatalf("fetchUserInfo calls = %d, want 1 (cached)", userInfoFetchCount)
	}

	if quotaSummaryCount != 1 || adminControlsCount != 1 || listExperimentsCount != 1 {
		t.Fatalf(
			"startup calls = (quota=%d, admin=%d, exp=%d), want (1, 1, 1)",
			quotaSummaryCount,
			adminControlsCount,
			listExperimentsCount,
		)
	}

	if writeACLsCount != 1 {
		t.Fatalf("writeTrajectoryAcls calls = %d, want 1 (cached per trajectory)", writeACLsCount)
	}

	if modelFetchCount != 1 {
		t.Fatalf("fetchAvailableModels calls = %d, want 1 (cached)", modelFetchCount)
	}

	if len(envelopes) != 2 {
		t.Fatalf("captured envelopes = %d, want 2", len(envelopes))
	}

	labels1 := envelopes[0].Request.Labels
	labels2 := envelopes[1].Request.Labels
	if labels1 == nil || labels2 == nil {
		t.Fatal("expected populated CLI labels on both turns")
	}

	if labels1.TrajectoryID != labels2.TrajectoryID {
		t.Fatalf(
			"TrajectoryID drifted across turns: %q vs %q",
			labels1.TrajectoryID,
			labels2.TrajectoryID,
		)
	}

	if gotACLTrajectoryID != labels1.TrajectoryID {
		t.Fatalf(
			"writeTrajectoryAcls trajectoryId = %q, want %q",
			gotACLTrajectoryID,
			labels1.TrajectoryID,
		)
	}

	wantExec1 := cliUUID("execution:" + labels1.CascadeID + ":1")
	wantExec2 := cliUUID("execution:" + labels2.CascadeID + ":2")
	if !isCanonicalUUID(labels1.LastExecutionID) ||
		!isCanonicalUUID(labels2.LastExecutionID) ||
		labels1.LastExecutionID != wantExec1 ||
		labels2.LastExecutionID != wantExec2 ||
		labels1.LastExecutionID == labels2.LastExecutionID {
		t.Fatalf(
			"LastExecutionID = (%q, %q), want distinct UUIDs (%q, %q)",
			labels1.LastExecutionID,
			labels2.LastExecutionID,
			wantExec1,
			wantExec2,
		)
	}

	if labels1.RequestID != labels1.TrajectoryID+"-0" ||
		labels2.RequestID != labels2.TrajectoryID+"-1" {
		t.Fatalf(
			"labels.RequestID = (%q, %q), want (-0, -1) suffixes",
			labels1.RequestID,
			labels2.RequestID,
		)
	}

	if labels1.LastStepIndex != "0" || labels2.LastStepIndex != "2" {
		t.Fatalf(
			"LastStepIndex = (%q, %q), want (0, 2)",
			labels1.LastStepIndex,
			labels2.LastStepIndex,
		)
	}

	if labels1.ModelEnum != claudeEnum || labels2.ModelEnum != claudeEnum {
		t.Fatalf("ModelEnum = (%q, %q), want %q", labels1.ModelEnum, labels2.ModelEnum, claudeEnum)
	}

	if labels1.UsedClaude != "true" || labels1.UsedClaudeConservative != "true" ||
		labels1.UsedNonGeminiModel != "true" {
		t.Fatalf(
			"Claude flags = (%q, %q, %q), want all true",
			labels1.UsedClaude,
			labels1.UsedClaudeConservative,
			labels1.UsedNonGeminiModel,
		)
	}
}

func TestCountModelTurnsAndUserExecutionsAcrossToolLoop(t *testing.T) {
	toolCall := content{
		Role: roleModel,
		Parts: []part{
			{
				FunctionCall: &functionCall{
					ID:   "call-1",
					Name: "run_command",
					Args: json.RawMessage(`{}`),
				},
			},
		},
	}
	toolResp := content{
		Role: roleModel,
		Parts: []part{
			functionResponsePart(&functionResponse{
				ID:       "call-1",
				Name:     "run_command",
				Response: functionOutput{Output: "ok"},
			}),
		},
	}
	sysMsg := wrapDeveloperAsSystemMessage(content{
		Role:  roleDeveloper,
		Parts: []part{textPart("hook")},
	})

	turn1 := []content{
		{Role: roleUser, Parts: []part{textPart("<USER_REQUEST>\nfirst\n</USER_REQUEST>")}},
		sysMsg,
	}
	turn1ToolLoop := append(append([]content(nil), turn1...), toolCall, toolResp)
	turn2 := append(
		append([]content(nil), turn1ToolLoop...),
		content{Role: roleModel, Parts: []part{textPart("done")}},
		content{Role: roleUser, Parts: []part{textPart("<USER_REQUEST>\nsecond\n</USER_REQUEST>")}},
	)

	if got := countModelTurns(turn1); got != 0 {
		t.Fatalf("countModelTurns(turn1) = %d, want 0", got)
	}

	if got := countModelTurns(turn1ToolLoop); got != 1 {
		t.Fatalf("countModelTurns(turn1ToolLoop) = %d, want 1 (skip tool response)", got)
	}

	if got := countModelTurns(turn2); got != 2 {
		t.Fatalf("countModelTurns(turn2) = %d, want 2", got)
	}

	if got := countUserExecutions(turn1); got != 1 {
		t.Fatalf("countUserExecutions(turn1) = %d, want 1", got)
	}

	if got := countUserExecutions(turn1ToolLoop); got != 1 {
		t.Fatalf("countUserExecutions(turn1ToolLoop) = %d, want 1", got)
	}

	if got := countUserExecutions(turn2); got != 2 {
		t.Fatalf("countUserExecutions(turn2) = %d, want 2", got)
	}

	env1, err := NewCodeAssistEnvelope(
		GenerateContentRequest{Contents: turn1},
		EnvelopeMetadata{
			Model:          "gemini-4-neon-high",
			Project:        "aicode-consumers",
			ConversationID: cliUUID("chat-loop"),
			SessionID:      cliSessionID("chat-loop"),
			UUID:           cliUUID("trajectory:chat-loop"),
			Step:           len(turn1),
			Turn:           countModelTurns(turn1),
			Execution:      countUserExecutions(turn1),
			Labels:         &CodeAssistLabels{},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	env1Tool, err := NewCodeAssistEnvelope(
		GenerateContentRequest{Contents: turn1ToolLoop},
		EnvelopeMetadata{
			Model:          "gemini-4-neon-high",
			Project:        "aicode-consumers",
			ConversationID: cliUUID("chat-loop"),
			SessionID:      cliSessionID("chat-loop"),
			UUID:           cliUUID("trajectory:chat-loop"),
			Step:           len(turn1ToolLoop),
			Turn:           countModelTurns(turn1ToolLoop),
			Execution:      countUserExecutions(turn1ToolLoop),
			Labels:         &CodeAssistLabels{},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	env2, err := NewCodeAssistEnvelope(
		GenerateContentRequest{Contents: turn2},
		EnvelopeMetadata{
			Model:          "gemini-4-neon-high",
			Project:        "aicode-consumers",
			ConversationID: cliUUID("chat-loop"),
			SessionID:      cliSessionID("chat-loop"),
			UUID:           cliUUID("trajectory:chat-loop"),
			Step:           len(turn2),
			Turn:           countModelTurns(turn2),
			Execution:      countUserExecutions(turn2),
			Labels:         &CodeAssistLabels{},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if env1.Request.Labels.LastExecutionID != env1Tool.Request.Labels.LastExecutionID {
		t.Fatalf(
			"LastExecutionID changed during tool loop: %q vs %q",
			env1.Request.Labels.LastExecutionID,
			env1Tool.Request.Labels.LastExecutionID,
		)
	}

	if env1Tool.Request.Labels.LastExecutionID == env2.Request.Labels.LastExecutionID {
		t.Fatalf(
			"LastExecutionID did not rotate on new user prompt: %q",
			env2.Request.Labels.LastExecutionID,
		)
	}
}

type staticBaselineTokenAuth string

func (s staticBaselineTokenAuth) Token(context.Context) (string, error) { return string(s), nil }

func (s staticBaselineTokenAuth) ForceRefresh(
	context.Context,
) (string, error) {
	return string(s), nil
}

type noopBaselineEventWriter struct{}

func (noopBaselineEventWriter) WriteEvent(render.Event) error { return nil }
func (noopBaselineEventWriter) Flush() error                  { return nil }
