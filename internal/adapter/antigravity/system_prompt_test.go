package antigravity

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
)

func TestApplySystemPromptPrefixWrapsCallerInstructionsInUserRules(t *testing.T) {
	const prefix = "<identity>\nYou are Antigravity.\n</identity>"

	body := GenerateContentRequest{
		SystemInstruction: &content{
			Role:  roleUser,
			Parts: []part{textPart("You are Codex.")},
		},
	}

	applySystemPromptPrefix(&body, prefix)

	if body.SystemInstruction == nil || len(body.SystemInstruction.Parts) != 1 {
		t.Fatalf("SystemInstruction = %+v, want 1 text part", body.SystemInstruction)
	}

	got := *body.SystemInstruction.Parts[0].Text
	if !strings.HasPrefix(got, prefix+"\n<user_rules>\n") {
		t.Fatalf("prefixed prompt = %q, want prefix + <user_rules>", got)
	}

	if !strings.Contains(got, "You are Codex.") {
		t.Fatalf("prefixed prompt = %q, want caller instructions preserved", got)
	}
}

func TestApplySystemPromptPrefixSkipsWhenIdentityAlreadyPresent(t *testing.T) {
	const existing = "<identity>\nAlready native.\n</identity>\nRules"

	body := GenerateContentRequest{
		SystemInstruction: &content{
			Role:  roleUser,
			Parts: []part{textPart(existing)},
		},
	}

	applySystemPromptPrefix(&body, "<identity>\nOther.\n</identity>")

	got := *body.SystemInstruction.Parts[0].Text
	if got != existing {
		t.Fatalf("prompt changed despite existing <identity>: %q", got)
	}
}

func TestApplyUserRequestWrappers(t *testing.T) {
	const prefix = "<identity>\nYou are Antigravity.\n</identity>"
	img := inlineDataPart(&inlineData{
		MIMEType: "image/png",
		Data:     "AQ==",
	})

	body := GenerateContentRequest{
		Contents: []content{
			{Role: roleUser, Parts: []part{textPart("first part"), textPart("second part"), img}},
			{Role: roleModel, Parts: []part{textPart("reply")}},
			{
				Role:  roleUser,
				Parts: []part{textPart("<USER_REQUEST>\nalready wrapped\n</USER_REQUEST>")},
			},
			wrapDeveloperAsSystemMessage(content{
				Role:  roleDeveloper,
				Parts: []part{textPart("hook rule")},
			}),
		},
	}

	applyUserRequestWrappers(&body, prefix)

	const wantFirst = "<USER_REQUEST>\nfirst part\n\nsecond part\n</USER_REQUEST>"
	if len(body.Contents[0].Parts) != 2 || body.Contents[0].Parts[0].Text == nil ||
		*body.Contents[0].Parts[0].Text != wantFirst || body.Contents[0].Parts[1].InlineData == nil {
		t.Fatalf("wrapped user turn = %+v, want wrapped text + image", body.Contents[0].Parts)
	}

	if *body.Contents[2].Parts[0].Text != "<USER_REQUEST>\nalready wrapped\n</USER_REQUEST>" {
		t.Fatalf("already-wrapped user turn changed: %q", *body.Contents[2].Parts[0].Text)
	}

	if strings.Contains(*body.Contents[3].Parts[0].Text, "<USER_REQUEST>") {
		t.Fatalf(
			"system message should not be wrapped in USER_REQUEST: %q",
			*body.Contents[3].Parts[0].Text,
		)
	}

	// Empty prefix leaves user content untouched.
	unwrapped := GenerateContentRequest{
		Contents: []content{{Role: roleUser, Parts: []part{textPart("plain")}}},
	}
	applyUserRequestWrappers(&unwrapped, "")
	if *unwrapped.Contents[0].Parts[0].Text != "plain" {
		t.Fatalf("empty prefix modified user text: %q", *unwrapped.Contents[0].Parts[0].Text)
	}
}

func TestProviderFetchesAICodeConfigOncePerSession(t *testing.T) {
	const cliUA = "antigravity/cli/1.6.4 (aidev_client; os_type=darwin; arch=arm64; cl=1051926885; auth_method=consumer)"

	var (
		configFetchCount   int
		licensesFetchCount int
		gotMethod          string
		gotContentType     string
		gotAccountTrack    string
	)

	aicodeServer := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case fetchConfigPath:
				configFetchCount++
				gotMethod = r.Method
				gotContentType = r.Header.Get("Content-Type")
				gotAccountTrack = r.Header.Get(outboundAicodeAccountTrack)
			case fetchLicensesPath:
				licensesFetchCount++
			default:
				t.Errorf("unexpected aicode path %q", r.URL.Path)
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		}),
	)
	defer aicodeServer.Close()

	codeAssistServer := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1internal:fetchUserInfo",
				"/v1internal:retrieveUserQuotaSummary",
				"/v1internal:fetchAdminControls",
				"/v1internal:listExperiments",
				"/v1internal:writeTrajectoryAcls":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			case streamGenerateContentPath:
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(
					w,
					"data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n",
				)
			default:
				t.Errorf("unexpected code assist path %q", r.URL.Path)
			}
		}),
	)
	defer codeAssistServer.Close()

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
						ObservedValues: []string{"consumer"},
					},
				},
				Body: mitm.Body{
					BodyType: "json_object",
					Fields: []mitm.Field{
						{
							Name:      "request",
							Kind:      mitm.FieldKindObject,
							SubFields: []mitm.Field{{Name: "labels", Kind: mitm.FieldKindObject}},
						},
					},
				},
				FeatureVectors: []mitm.RequestFeatures{
					{
						ModelID:          "gemini-4-neon-medium",
						ModelEnum:        "MODEL_PLACEHOLDER_M533",
						TrajectorySource: "CORTEX_TRAJECTORY_SOURCE_CLI",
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
		capture.BaselineChange{Upstream: "antigravity", Snapshot: rawSnap},
	); err != nil {
		t.Fatalf("PutBaseline: %v", err)
	}

	httpClient := codeAssistServer.Client()
	// Both TLS servers use self-signed certs; route aicodeServer via its own transport.
	baseTransport := httpClient.Transport
	aicodeTransport := aicodeServer.Client().Transport
	httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == strings.TrimPrefix(aicodeServer.URL, "https://") {
			return aicodeTransport.RoundTrip(r)
		}

		return baseTransport.RoundTrip(r)
	})

	backend, err := NewProvider(
		provider.Deps{
			Config: config.AdapterConfig{
				Antigravity: config.AdapterAntigravity{
					BaseURL:       codeAssistServer.URL,
					AICodeBaseURL: aicodeServer.URL,
					Project:       "aicode-consumers",
				},
			},
			Auth:       staticBaselineTokenAuth("test-token"),
			HTTPClient: httpClient,
			Now:        func() time.Time { return time.Unix(1798171044, 0) },
		},
		WithCaptureStore(store),
	)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	req := resolver.ResolvedRequest{
		Model:     "gemini-4-neon-medium",
		RequestID: "exec-1",
		OpenAI: openai.ChatRequest{
			Messages: []openai.ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		},
	}

	for range 2 {
		if _, err := backend.Execute(t.Context(), req, noopBaselineEventWriter{}); err != nil {
			t.Fatalf("Execute: %v", err)
		}
	}

	if configFetchCount != 1 {
		t.Fatalf("fetchConfig calls = %d, want 1 (cached)", configFetchCount)
	}

	if licensesFetchCount != 1 {
		t.Fatalf("fetchLicenses calls = %d, want 1 (cached)", licensesFetchCount)
	}

	if gotMethod != http.MethodGet {
		t.Fatalf("fetchConfig method = %q, want GET", gotMethod)
	}

	if gotContentType != "" {
		t.Fatalf("fetchConfig Content-Type = %q, want empty", gotContentType)
	}

	if gotAccountTrack != "consumer" {
		t.Fatalf("fetchConfig X-Aicode-Account-Track = %q, want consumer", gotAccountTrack)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}
