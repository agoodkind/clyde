package test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter"
	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
)

type agentTestAuth struct{}

func (agentTestAuth) Token(context.Context) (string, error) {
	return "fixture", nil
}

func agentListener(t *testing.T) net.Listener {
	t.Helper()
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func agentAdapter(t *testing.T, requests chan<- antigravity.CodeAssistRequest) []string {
	t.Helper()
	return scriptedAgentAdapter(t, requests, nil)
}

func scriptedAgentAdapter(
	t *testing.T,
	requests chan<- antigravity.CodeAssistRequest,
	replies <-chan string,
) []string {
	t.Helper()
	store, err := capture.Open(t.Context(), capture.Config{Dir: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StartWriter(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background(), "test cleanup") })
	snapshot, err := json.Marshal(mitm.Snapshot{
		Flavors: []mitm.FlavorShape{
			{
				Slug: "antigravity-cli",
				FeatureVectors: []mitm.RequestFeatures{
					{
						TrajectorySource: "CORTEX_TRAJECTORY_SOURCE_CLI",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutBaseline(
		t.Context(),
		capture.BaselineChange{
			Upstream: "antigravity",
			Snapshot: snapshot,
		},
	); err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1internal:streamGenerateContent" {
				_, _ = io.WriteString(w, `{"flags":[]}`)
				return
			}

			var envelope antigravity.CodeAssistEnvelope
			if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
				t.Error(err)
			}
			select {
			case requests <- envelope.Request:
			default:
				t.Error("unexpected additional generation")
			}
			part := `{"text":"ok"}`
			if replies != nil {
				select {
				case part = <-replies:
				default:
					t.Error("missing scripted Gemini reply")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[`+part+`]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":2,"candidatesTokenCount":3,"thoughtsTokenCount":1,"totalTokenCount":14}}}`+"\n\n",
			)
		}),
	)
	_ = upstream.Listener.Close()
	upstream.Listener = agentListener(t)
	upstream.Start()
	t.Cleanup(upstream.Close)

	generic, cursor := agentListener(t), agentListener(t)
	cfg := config.AdapterConfig{
		ClientIdentity: config.AdapterClientIdentity{
			SystemPromptPrefix:      "fixture",
			BetaHeader:              "test",
			UserAgent:               "test",
			StainlessPackageVersion: "0",
			StainlessRuntime:        "node",
			StainlessRuntimeVersion: "v0",
			CCVersion:               "1.0.0",
			CCEntrypoint:            "ci",
		},
		Port:              generic.Addr().(*net.TCPAddr).Port,
		CursorIngressPort: cursor.Addr().(*net.TCPAddr).Port,
		Antigravity: config.AdapterAntigravity{
			ClientID:           "fixture-client",
			ClientSecret:       "fixture-secret",
			Enabled:            true,
			BaseURL:            upstream.URL,
			Project:            "fixture",
			SystemPromptPrefix: "<identity>test</identity>",
		},
		ModelRoutes: []config.AdapterModelRoute{
			{
				Match:    "gemini-*",
				Provider: config.AdapterModelProviderAntigravity,
				Surfaces: []config.AdapterIngressSurface{
					config.AdapterIngressOpenAI,
					config.AdapterIngressCursor,
				},
				WireModelPolicy:  config.AdapterWireModelPolicyPreserve,
				CapabilityPolicy: config.AdapterWildcardCapabilityPolicyPassthrough,
			},
		},
	}
	srv, err := adapter.New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		adapter.Deps{
			GetAuth:      func(resolver.ProviderID) provider.AuthLookup { return agentTestAuth{} },
			ReplyStore:   replay.Store{Path: filepath.Join(t.TempDir(), "replay.db")},
			CaptureStore: store,
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- srv.StartOnListeners(t.Context(), generic, cursor) }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return []string{generic.Addr().String(), cursor.Addr().String()}
}

type agentClient struct {
	listener string
	requests <-chan antigravity.CodeAssistRequest
	tools    string
}

func (a agentClient) send(t *testing.T, thread, parent, input string) antigravity.CodeAssistRequest {
	t.Helper()
	body := `{"model":"gemini-fixture","input":` + input + a.tools + `}`
	r, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"http://"+a.listener+"/v1/responses",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Thread-Id", thread)
	r.Header.Set("Session-Id", "root")
	if parent != "" {
		r.Header.Set("X-Openai-Subagent", "collab_spawn")
		r.Header.Set("X-Codex-Parent-Thread-Id", parent)
	}
	rec, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Body.Close()
	data, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if rec.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", rec.StatusCode, data)
	}
	var got antigravity.CodeAssistRequest
	select {
	case got = <-a.requests:
	default:
		t.Fatal("missing generation")
	}
	if got.Labels == nil {
		t.Fatal("generation omitted conversation labels")
	}
	return got
}

func TestResponsesAgentConversations(t *testing.T) {
	requests := make(chan antigravity.CodeAssistRequest, 1)
	const first = "01941234-0000-7000-8000-000000000001"
	const second = "01941234-0000-7000-8000-000000000002"
	const prompt = `[{"role":"user","content":"probe"}]`
	const history = `[
		{"role":"user","content":"delegate"},
		{"type":"function_call","name":"spawn_agent","namespace":"multi_agent_v1","call_id":"call_1","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"{\"agent_id\":\"` + first + `\"}"},
		{"role":"user","content":"<subagent_notification>\n{\"agent_path\":\"` + first + `\",\"status\":{\"completed\":\"verified\"}}\n</subagent_notification>"},
		{"role":"user","content":"<subagent_notification>\n{\"agent_path\":\"` + second + `\",\"status\":{\"completed\":\"unmatched\"}}\n</subagent_notification>"}
	]`
	for _, listener := range agentAdapter(t, requests) {
		t.Run(
			listener,
			func(t *testing.T) {
				client := agentClient{listener: listener, requests: requests}
				send := func(thread, parent, input string) antigravity.CodeAssistRequest {
					t.Helper()
					return client.send(t, thread, parent, input)
				}
				root := send("root", "", history)
				child := send(first, "root", prompt)
				sibling := send(second, "root", prompt)
				nested := send("nested", first, prompt)
				matched := send("root", "", strings.Replace(history, "verified", "ok", 1))
				wantEdge := "3=" + child.Labels.CascadeID + "@" + child.Labels.LastStepIndex + "|" + root.Labels.CascadeID
				if matched.Labels.InboundEdges != wantEdge || root.Labels.InboundEdges != "" {
					t.Fatalf(
						"report links = %q, unmatched = %q, want %q only for the matching reply",
						matched.Labels.InboundEdges,
						root.Labels.InboundEdges,
						wantEdge,
					)
				}
				if root.Labels.ParentCascadeID != "" || root.Labels.SubagentType != "" || root.Labels.RootCascadeID != root.Labels.CascadeID {
					t.Fatal("unexpected root labels")
				}
				if child.SessionID == sibling.SessionID || child.Labels.CascadeID == sibling.Labels.CascadeID {
					t.Fatal("siblings share an identity")
				}
				for _, agent := range []antigravity.CodeAssistRequest{child, sibling, nested} {
					if agent.Labels.RootCascadeID != root.Labels.CascadeID || agent.Labels.SubagentType != "self" {
						t.Errorf("unexpected subagent labels %+v", agent.Labels)
					}
				}
				if child.Labels.ParentCascadeID != root.Labels.CascadeID || sibling.Labels.ParentCascadeID != root.Labels.CascadeID || nested.Labels.ParentCascadeID != child.Labels.CascadeID {
					t.Fatal("subagent parent does not match the spawning conversation")
				}
				var messages []string
				for _, entry := range root.Contents {
					for _, part := range entry.Parts {
						if part.Text != nil {
							messages = append(messages, *part.Text)
						}
					}
				}
				if len(messages) != 3 || !strings.Contains(
					messages[1],
					"<SYSTEM_MESSAGE>",
				) || !strings.Contains(
					messages[1],
					"sender="+first+" status=completed content=verified",
				) || strings.Contains(
					messages[1],
					"<USER_REQUEST>",
				) || !strings.HasPrefix(messages[2], "<USER_REQUEST>") {
					t.Fatalf("unexpected message wrappers %q", messages)
				}
			},
		)
	}
}
