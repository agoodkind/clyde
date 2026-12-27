package daemon_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/mitm/capture"
)

func TestOneOffAdapterRecordsBothExchanges(t *testing.T) {
	t.Setenv("CLYDE_ADAPTER_TOKEN", "")
	upstream := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"local","output":[]}`)
		}),
	)
	t.Cleanup(upstream.Close)

	cfg := config.NewConfigWithDefaults()
	cfg.Adapter.ClientIdentity = config.AdapterClientIdentity{
		SystemPromptPrefix:      "test",
		StainlessPackageVersion: "test",
		StainlessRuntime:        "go",
		StainlessRuntimeVersion: "test",
		CCVersion:               "test",
		CCEntrypoint:            "test",
	}
	cfg.Adapter.ModelProfiles = map[string]config.AdapterModelProfile{
		"local": {
			Contexts:        []config.AdapterModelProfileContext{{Name: "standard", Tokens: 8000}},
			MaxOutputTokens: 1000,
			SupportsTools:   new(true),
			SupportsVision:  new(false),
		},
	}
	cfg.Adapter.PassthroughOverrides = map[string]config.AdapterPassthroughOverride{
		"local": {BaseURL: upstream.URL, Model: "local"},
	}
	cfg.Adapter.Models = map[string]config.AdapterModelDeclaration{
		"local": {
			Provider:            config.AdapterModelProviderPassthroughOverride,
			WireModel:           "local",
			Profile:             "local",
			PassthroughOverride: "local",
		},
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ready := make(chan string, 1)
	done := make(chan error, 1)
	var saved []capture.Summary
	opts := daemon.ListenerOptions{
		Mode:      daemon.ListenerAdapter,
		Dir:       t.TempDir(),
		Ready:     func(address, _ string) { ready <- address },
		Committed: func(row capture.Summary) { saved = append(saved, row) },
	}
	go func() {
		done <- daemon.RunListener(ctx, cfg, opts, slog.Default())
	}()

	var address string
	select {
	case address = <-ready:
	case err := <-done:
		t.Fatalf("adapter stopped before startup: %v", err)
	}

	url := "http://" + address + "/v1/responses"
	input := strings.NewReader(`{"model":"local","input":"test"}`)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, input)
	if err != nil {
		t.Fatal(err)
	}

	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}

	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	stop()
	if runErr := <-done; runErr != nil {
		t.Fatal(runErr)
	}

	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("adapter replied %d: %s, read error %v", response.StatusCode, body, err)
	}

	if len(saved) != 2 || saved[0].Client != "adapter.passthrough" ||
		saved[1].Client != "adapter.ingress" {
		t.Fatalf("expected provider and client exchanges, got %+v", saved)
	}
}
