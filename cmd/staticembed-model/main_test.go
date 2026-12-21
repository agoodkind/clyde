package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/clyde/internal/conversation/staticembed/modelfetch"
)

const (
	testFileMode     = 0o644
	testManifestName = "manifest.json"
	testModelName    = "model.bin"
)

type testManifest struct {
	Repository string     `json:"repository"`
	Revision   string     `json:"revision"`
	License    string     `json:"license"`
	Files      []testFile `json:"files"`
}

type testFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

func writeTestManifest(t *testing.T, directory string, content []byte) {
	t.Helper()
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	entry := testManifest{
		Repository: "example/model",
		Revision:   "rev123",
		License:    "MIT",
		Files: []testFile{
			{
				Name:   testModelName,
				SHA256: digest,
				Bytes:  int64(len(content)),
			},
		},
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}

	manifestPath := filepath.Join(directory, testManifestName)
	writeErr := os.WriteFile(manifestPath, encoded, testFileMode)
	if writeErr != nil {
		t.Fatalf("write manifest: %v", writeErr)
	}
}

func newTestFetcher(server *httptest.Server, directory string) modelfetch.Fetcher {
	modelFetcher := modelfetch.DefaultFetcher()
	modelFetcher.Client = server.Client()
	modelFetcher.Directory = directory
	modelFetcher.BaseURL = server.URL
	modelFetcher.Sleep = func(_ context.Context, _ time.Duration) error {
		return nil
	}

	return modelFetcher
}

func TestRunSkipsDownloadOnValidCache(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	payload := []byte("cached-model-bytes")
	writeTestManifest(t, directory, payload)
	cachedPath := filepath.Join(directory, testModelName)
	if err := os.WriteFile(cachedPath, payload, testFileMode); err != nil {
		t.Fatalf("write cached file: %v", err)
	}

	var requests atomic.Int32
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			writer.WriteHeader(http.StatusInternalServerError)
		}),
	)
	defer server.Close()

	modelFetcher := newTestFetcher(server, directory)
	if err := modelfetch.Run(t.Context(), modelFetcher); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if got := requests.Load(); got != 0 {
		t.Fatalf("request count = %d, want 0", got)
	}
}

func TestRunRetriesTooManyRequestsWithRetryAfter(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	payload := []byte("downloaded-after-429")
	writeTestManifest(t, directory, payload)

	fixedNow := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	httpDate := fixedNow.Add(15 * time.Second).Format(http.TimeFormat)

	var requests atomic.Int32
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			attempt := requests.Add(1)
			switch attempt {
			case 1:
				writer.Header().Set("Retry-After", "7")
				writer.WriteHeader(http.StatusTooManyRequests)
			case 2:
				writer.Header().Set("Retry-After", httpDate)
				writer.WriteHeader(http.StatusTooManyRequests)
			case 3:
				writer.Header().Set("Retry-After", "120")
				writer.WriteHeader(http.StatusTooManyRequests)
			default:
				writer.WriteHeader(http.StatusOK)
				_, _ = writer.Write(payload)
			}
		}),
	)
	defer server.Close()

	var recordedDelays []time.Duration
	modelFetcher := newTestFetcher(server, directory)
	modelFetcher.Now = func() time.Time { return fixedNow }
	modelFetcher.Sleep = func(_ context.Context, delay time.Duration) error {
		recordedDelays = append(recordedDelays, delay)

		return nil
	}

	if err := modelfetch.Run(t.Context(), modelFetcher); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if got := requests.Load(); got != 4 {
		t.Fatalf("request count = %d, want 4", got)
	}

	wantDelays := []time.Duration{7 * time.Second, 15 * time.Second, 60 * time.Second}
	if len(recordedDelays) != len(wantDelays) {
		t.Fatalf("delays = %v, want %v", recordedDelays, wantDelays)
	}

	for index, want := range wantDelays {
		if recordedDelays[index] != want {
			t.Fatalf("delay[%d] = %v, want %v", index, recordedDelays[index], want)
		}
	}

	gotBytes, err := os.ReadFile(filepath.Join(directory, testModelName))
	if err != nil {
		t.Fatalf("read downloaded model: %v", err)
	}

	if string(gotBytes) != string(payload) {
		t.Fatalf("downloaded bytes = %q, want %q", gotBytes, payload)
	}
}

func TestRunRetriesServerErrorsWithExponentialBackoff(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	payload := []byte("downloaded-after-5xx")
	writeTestManifest(t, directory, payload)

	var requests atomic.Int32
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			attempt := requests.Add(1)
			switch attempt {
			case 1:
				writer.Header().Set("Retry-After", "not-a-delay")
				writer.WriteHeader(http.StatusBadGateway)
			case 2:
				writer.Header().Set("Retry-After", "0")
				writer.WriteHeader(http.StatusServiceUnavailable)
			case 3:
				writer.WriteHeader(http.StatusInternalServerError)
			default:
				writer.WriteHeader(http.StatusOK)
				_, _ = writer.Write(payload)
			}
		}),
	)
	defer server.Close()

	var recordedDelays []time.Duration
	modelFetcher := newTestFetcher(server, directory)
	modelFetcher.Sleep = func(_ context.Context, delay time.Duration) error {
		recordedDelays = append(recordedDelays, delay)

		return nil
	}

	if err := modelfetch.Run(t.Context(), modelFetcher); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	wantDelays := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
	if len(recordedDelays) != len(wantDelays) {
		t.Fatalf("delays = %v, want %v", recordedDelays, wantDelays)
	}

	for index, want := range wantDelays {
		if recordedDelays[index] != want {
			t.Fatalf("delay[%d] = %v, want %v", index, recordedDelays[index], want)
		}
	}
}

func TestRunDoesNotRetryNotFound(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	writeTestManifest(t, directory, []byte("missing-model"))

	var requests atomic.Int32
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			writer.WriteHeader(http.StatusNotFound)
		}),
	)
	defer server.Close()

	modelFetcher := newTestFetcher(server, directory)
	err := modelfetch.Run(t.Context(), modelFetcher)
	if !errors.Is(err, modelfetch.ErrUnexpectedHTTPStatus) {
		t.Fatalf("Run() error = %v, want %v", err, modelfetch.ErrUnexpectedHTTPStatus)
	}

	if got := requests.Load(); got != 1 {
		t.Fatalf("request count = %d, want 1", got)
	}
}

func TestRunExhaustsRetries(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	writeTestManifest(t, directory, []byte("never-available"))

	var requests atomic.Int32
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			writer.WriteHeader(http.StatusServiceUnavailable)
		}),
	)
	defer server.Close()

	var recordedDelays []time.Duration
	modelFetcher := newTestFetcher(server, directory)
	modelFetcher.Sleep = func(_ context.Context, delay time.Duration) error {
		recordedDelays = append(recordedDelays, delay)

		return nil
	}

	err := modelfetch.Run(t.Context(), modelFetcher)
	if err == nil {
		t.Fatal("Run() error = nil, want error")
	}

	wantAttempts := int32(modelFetcher.MaxRetries + 1)
	if got := requests.Load(); got != wantAttempts {
		t.Fatalf("request count = %d, want %d", got, wantAttempts)
	}

	if len(recordedDelays) != modelFetcher.MaxRetries {
		t.Fatalf("sleep count = %d, want %d", len(recordedDelays), modelFetcher.MaxRetries)
	}
}

func TestRunCancelsDuringBackoff(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	writeTestManifest(t, directory, []byte("canceled-model"))

	var requests atomic.Int32
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			writer.Header().Set("Retry-After", "30")
			writer.WriteHeader(http.StatusTooManyRequests)
		}),
	)
	defer server.Close()

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	modelFetcher := modelfetch.DefaultFetcher()
	modelFetcher.Client = server.Client()
	modelFetcher.Directory = directory
	modelFetcher.BaseURL = server.URL

	err := modelfetch.Run(ctx, modelFetcher)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want %v", err, context.Canceled)
	}

	if got := requests.Load(); got != 1 {
		t.Fatalf("request count = %d, want 1", got)
	}
}
