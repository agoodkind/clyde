package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"goodkind.io/clyde/internal/adapter/files"
	"goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/adapter/responsestore"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
)

type pairReplayDestination struct {
	provider             resolver.ProviderID
	model                string
	callKind, callID     string
	resultKind, resultID string
}

func TestSavedHistoryAcrossProviderPairs(t *testing.T) {
	destinations := []pairReplayDestination{
		{
			resolver.ProviderAnthropic,
			"claude-future",
			`"type":"tool_use"`,
			`"id":"call_first_0"`,
			`"type":"tool_result"`,
			`"tool_use_id":"call_first_0"`,
		},
		{
			resolver.ProviderAntigravity,
			"gemini-fixture",
			`"functionCall":{`,
			`"id":"call_first_0"`,
			`"functionResponse":{`,
			`"id":"call_first_0"`,
		},
		{
			resolver.ProviderCodex,
			"gpt-future",
			`"type":"function_call"`,
			`"call_id":"call_first_0"`,
			`"type":"function_call_output"`,
			`"call_id":"call_first_0"`,
		},
	}

	for _, source := range destinations {
		for _, target := range destinations {
			if source.provider == target.provider {
				continue
			}

			t.Run(
				source.provider.String()+"_to_"+target.provider.String(),
				func(t *testing.T) {
					srv, readWire := newReplayPairFixture(t, target.provider)
					srv.deps.Files.Dir = t.TempDir()
					fileID := saveReplayPairPDF(t, srv)
					input := replayPairFileInput(fileID)
					output := fmt.Sprintf(
						`{"model":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"prior answer"}]},%s]}`,
						source.model,
						firstCall,
					)
					const next = firstResult + `,{"type":"message","role":"user","content":"next question"}`
					response := continueToolTurn(
						t,
						srv,
						source.provider.String(),
						target.model,
						input,
						output,
						next,
					)
					if response.Code != http.StatusOK {
						t.Fatalf(
							"continue saved response: HTTP %d %s",
							response.Code,
							response.Body,
						)
					}

					assertReplayPairWire(t, readWire(), fileID, target)
				},
			)
		}
	}
}

func saveReplayPairPDF(t *testing.T, srv *Server) string {
	t.Helper()
	file, err := srv.deps.Files.Save(
		t.Context(),
		files.Upload{Filename: "report.pdf", Purpose: "user_data", MIMEType: "application/pdf"},
		strings.NewReader("%PDF-1.4"),
	)
	if err != nil {
		t.Fatal(err)
	}

	return file.ID
}

func replayPairFileInput(fileID string) string {
	return fmt.Sprintf(
		`[{"type":"message","role":"user","content":[{"type":"input_text","text":"prior question"},{"type":"input_file","file_id":%q}]}]`,
		fileID,
	)
}

func TestSavedClaudeTurnContinuesOnGemini(t *testing.T) {
	producer, readClaude := newClaudeReplayProducer(t)
	fileID := saveReplayPairPDF(t, producer)
	request := fmt.Sprintf(
		`{"model":"claude-future","input":%s,"tools":[{"type":"function","name":"read","parameters":{"type":"object"}}]}`,
		replayPairFileInput(fileID),
	)
	first := postReplayTurn(t, producer, "openai", request)
	if first.Code != http.StatusOK {
		t.Fatalf("save Claude response: HTTP %d %s", first.Code, first.Body)
	}

	wire := string(readClaude())
	if !strings.Contains(wire, `"type":"document"`) ||
		!strings.Contains(wire, "JVBERi0xLjQ=") || !strings.Contains(wire, `"name":"read"`) {
		t.Fatalf("Claude request omitted the PDF or tool declaration: %s", wire)
	}

	var original openai.ResponsesResponse
	if err := json.Unmarshal(first.Body.Bytes(), &original); err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(original.ID, responsestore.IDPrefix) ||
		original.Status != openai.ResponsesStatusCompleted {
		t.Fatalf("Claude did not return a completed saved response: %s", first.Body)
	}

	var callID string

	for _, item := range original.Output {
		if item.Type == "function_call" && item.Name == "read" && item.Arguments == `{"key":1}` {
			callID = item.CallID

			break
		}
	}

	if callID == "" {
		t.Fatalf("Claude response omitted the tool call: %s", first.Body)
	}

	record, err := producer.deps.Responses.Read(t.Context(), original.ID, time.Now())
	if err != nil || record.Provider != resolver.ProviderAnthropic.String() ||
		!strings.Contains(string(record.Input), fileID) {
		t.Fatalf("saved Claude history lost its origin or file reference: %v", err)
	}

	consumer, readGemini := newReplayPairFixture(t, resolver.ProviderAntigravity)
	consumer.token = producer.token
	consumer.deps.Files = files.Store{Dir: producer.deps.Files.Dir}
	consumer.deps.Responses = responsestore.Store{Dir: producer.deps.Responses.Dir}
	next := fmt.Sprintf(
		`{"model":"gemini-fixture","previous_response_id":%q,"input":[{"type":"function_call_output","call_id":%q,"output":"red"},{"role":"user","content":"next question"}]}`,
		original.ID,
		callID,
	)
	second := postReplayTurn(t, consumer, "cursor", next)
	if second.Code != http.StatusOK {
		t.Fatalf("continue saved Claude response: HTTP %d %s", second.Code, second.Body)
	}

	idField := fmt.Sprintf(`"id":%q`, callID)
	assertReplayPairWire(
		t,
		readGemini(),
		fileID,
		pairReplayDestination{
			provider:   resolver.ProviderAntigravity,
			model:      "gemini-fixture",
			callKind:   `"functionCall":{`,
			callID:     idField,
			resultKind: `"functionResponse":{`,
			resultID:   idField,
		},
	)
}

func newClaudeReplayProducer(t *testing.T) (*Server, func() []byte) {
	t.Helper()

	requests := make(chan json.RawMessage, 1)
	upstream := newLoopbackHTTPServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}

			select {
			case requests <- body:
			default:
				t.Error("unexpected extra Claude request")
			}

			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, claudeReplaySSE)
		}),
	)
	cfg := baseConfig()
	cfg.Anthropic.OAuth.MessagesURL = upstream.URL + "/v1/messages"
	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth:      func(resolver.ProviderID) adapterprovider.AuthLookup { return routingTestAuth{} },
			CaptureStore: seedClaudeReplayBaseline(t),
			Files:        files.Store{Dir: t.TempDir()},
			Responses: responsestore.Store{
				Dir: t.TempDir(),
			},
		},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatal(err)
	}

	srv.token = uuid.NewString()

	return srv, func() []byte { return readReplayPairWire(t, requests) }
}

const claudeReplaySSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_fixture","type":"message","role":"assistant","content":[],"usage":{"input_tokens":4,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"prior answer"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_fixture","name":"read","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"key\":1}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1,"output_tokens_details":{"thinking_tokens":0}}}

event: message_stop
data: {"type":"message_stop"}

`

func seedClaudeReplayBaseline(t *testing.T) *capture.Store {
	t.Helper()

	store, err := capture.Open(t.Context(), capture.Config{Dir: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close(context.Background(), "close Claude replay fixture") })
	if err := store.StartWriter(t.Context()); err != nil {
		t.Fatal(err)
	}

	snapshot := mitm.Snapshot{
		Upstream: mitm.Upstream{Name: "claude-code"},
		Flavors: []mitm.FlavorShape{
			{
				Slug: "claude-code-interactive-replay-fixture",
				Signature: mitm.Signature{
					BodyKeys: []string{
						"model",
						"max_tokens",
						"messages",
						"metadata",
						"stream",
						"system",
						"tools",
					},
				},
				Headers: []mitm.Header{
					{
						Name:           "user-agent",
						Classification: mitm.HeaderClassConstant,
						ObservedValues: []string{"claude-cli/1.0.0"},
					},
					{
						Name:           "anthropic-version",
						Classification: mitm.HeaderClassConstant,
						ObservedValues: []string{"2023-06-01"},
					},
					{
						Name:           "anthropic-beta",
						Classification: mitm.HeaderClassConstant,
						ObservedValues: []string{"oauth-2025-04-20,message-threads-2026-08-12"},
					},
				},
				FeatureVectors: []mitm.RequestFeatures{{ModelID: "claude-future"}},
			},
		},
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.PutBaseline(
		t.Context(),
		capture.BaselineChange{
			Timestamp: time.Now(),
			Upstream:  snapshot.Upstream.Name,
			Snapshot:  data,
		},
	); err != nil {
		t.Fatal(err)
	}

	return store
}

func newReplayPairFixture(
	t *testing.T,
	provider resolver.ProviderID,
) (*Server, func() []byte) {
	t.Helper()

	if provider == resolver.ProviderAntigravity {
		requests := make(chan json.RawMessage, 1)
		srv := newAntigravityRoutingServer(
			t,
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}

				select {
				case requests <- body:
				default:
					t.Error("unexpected extra Gemini request")
				}

				_, _ = io.WriteString(
					w,
					`data: {"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":1,"totalTokenCount":5}}}`+"\n\n",
				)
			}),
		)

		return srv, func() []byte { return readReplayPairWire(t, requests) }
	}

	fakes := newRoutingFakeEndpoints(t)
	srv := newRoutingIntegrationServer(t, fakes)
	if provider == resolver.ProviderAnthropic {
		return srv, func() []byte { return readReplayPairWire(t, fakes.anthReqs) }
	}

	return srv, func() []byte { return readReplayPairWire(t, fakes.codexReqs) }
}

func readReplayPairWire[Request any](
	t *testing.T,
	requests <-chan Request,
) []byte {
	t.Helper()
	if len(requests) != 1 {
		t.Fatalf("expected one destination request, got %d", len(requests))
	}

	wire, err := json.Marshal(<-requests)
	if err != nil {
		t.Fatal(err)
	}

	return wire
}

func assertReplayPairWire(
	t *testing.T,
	wire []byte,
	fileID string,
	target pairReplayDestination,
) {
	t.Helper()
	body := string(wire)
	if strings.Contains(body, fileID) {
		t.Fatalf("destination request used Clyde file ID instead of PDF bytes: %s", body)
	}

	remaining := body

	for _, value := range []string{
		`"prior question"`,
		"JVBERi0xLjQ=",
		`"prior answer"`,
		target.callKind,
		target.callID,
		target.resultKind,
		target.resultID,
		`"red"`,
		`"next question"`,
	} {
		_, after, found := strings.Cut(remaining, value)
		if !found {
			t.Fatalf("missing or out-of-order %q in destination request: %s", value, body)
		}

		remaining = after
	}
}
