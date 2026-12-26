package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/livetrack"
)

type failingPreparation struct{ adapterprovider.Provider }

func (*failingPreparation) ID() adapterresolver.ProviderID { return adapterresolver.ProviderCodex }

func (*failingPreparation) PrepareExecution(
	context.Context,
	adapterresolver.ResolvedRequest,
) (adapterprovider.Execution, error) {
	return nil, errors.New("request preparation failed")
}

func TestPreparedResponsesCodexExecutionUsesTrackedEgressContext(t *testing.T) {
	requestStarted := make(chan string, 1)
	unblockRequest := make(chan struct{})
	upstream := newLoopbackHTTPServer(
		t,
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if strings.Contains(request.URL.Path, "/wham/usage") {
				_, _ = writer.Write([]byte(`{}`))
				return
			}

			if request.URL.Path != "/backend-api/codex/responses" {
				writer.WriteHeader(http.StatusNotFound)
				return
			}

			var payload struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Errorf("decode request: %v", err)
			}

			requestStarted <- payload.Model
			select {
			case <-request.Context().Done():
			case <-unblockRequest:
				writer.Header().Set("Content-Type", "text/event-stream")
				_, _ = writer.Write([]byte(codexRoutingSSEBody()))
			}
		}),
	)
	t.Cleanup(func() {
		close(unblockRequest)
	})

	group := livetrack.NewGroup(livetrack.GroupOptions{Log: nil})
	cfg := baseConfig()
	cfg.Codex.Enabled = true
	cfg.Codex.BaseURL = upstream.URL + "/backend-api/codex/responses"
	cfg.Codex.WebsocketEnabled = false
	srv, err := New(
		context.Background(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth: func(adapterresolver.ProviderID) adapterprovider.AuthLookup {
				return routingTestAuth{}
			},
			Group: group,
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	resolved := adapterresolver.ResolvedRequest{
		Provider:  adapterresolver.ProviderCodex,
		Model:     "gpt-5.4",
		RequestID: "req-responses-egress",
		OpenAI: adapteropenai.ChatRequest{
			Messages: []adapteropenai.ChatMessage{
				{
					Role:    "user",
					Content: json.RawMessage(`"hello"`),
				},
			},
		},
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	prepared, err := srv.prepareResponsesProvider(request, &resolved)
	if err != nil {
		t.Fatalf("prepareResponsesProvider() error = %v", err)
	}

	approvedModel := resolved.Model
	resolved.Model = "changed-after-preparation"
	executeDone := make(chan error, 1)
	go func() {
		_, executeErr := prepared.execute(context.Background(), newProviderCollectorWriter(), srv)
		executeDone <- executeErr
	}()

	select {
	case model := <-requestStarted:
		if model != approvedModel {
			t.Errorf("executed model = %q, want %q", model, approvedModel)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Codex request did not start")
	}

	sessions := srv.egressRegistry.Snapshot()
	if len(sessions) != 2 {
		t.Fatalf(
			"active egress sessions = %d, want parent plus attempt: %+v",
			len(sessions),
			sessions,
		)
	}

	var parentID string
	var attemptParentID string

	for _, session := range sessions {
		if session.Meta.ParentRequestID != resolved.RequestID {
			t.Errorf(
				"session request id = %q, want %q",
				session.Meta.ParentRequestID,
				resolved.RequestID,
			)
		}

		switch session.Meta.AttemptNo {
		case 0:
			parentID = session.ID
		case 1:
			attemptParentID = session.ParentID
		default:
			t.Errorf("unexpected attempt number %d", session.Meta.AttemptNo)
		}
	}

	if parentID == "" || attemptParentID != parentID {
		t.Fatalf("parent id = %q attempt parent id = %q", parentID, attemptParentID)
	}

	group.Quiesce(
		context.Background(),
		"test.responses.force_close",
		livetrack.Budget{
			Cap:       50 * time.Millisecond,
			IdleGrace: 0,
		},
	)
	select {
	case executeErr := <-executeDone:
		if executeErr == nil {
			t.Error("Execute() error = nil, want cancellation error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Execute() did not return after force-close")
	}

	if active := srv.egressRegistry.Count(); active != 0 {
		t.Fatalf("active egress sessions after Execute = %d, want 0", active)
	}
}
