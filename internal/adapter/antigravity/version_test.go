package antigravity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolveClientVersionPrefersInstalledVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Info.plist")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	resolver := NewVersionResolver(VersionResolverOptions{
		ConfiguredVersion: "1.0.0",
		PlistPath:         path,
		ReadPlist: func(string) ([]byte, error) {
			return []byte("2.0.0\n"), nil
		},
	})

	version, err := resolver.Resolve(context.Background())
	if err != nil || version != "2.0.0" {
		t.Fatalf("version = %q, error = %v, want 2.0.0", version, err)
	}
}

func TestResolveClientVersionUsesConfigWhenAppIsAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Info.plist")
	readVersion := func(string) ([]byte, error) {
		t.Error("attempted to read an absent plist")

		return nil, os.ErrNotExist
	}

	resolver := NewVersionResolver(VersionResolverOptions{
		ConfiguredVersion: "1.0.0",
		PlistPath:         path,
		ManifestURL:       "http://[::1]:1/unreachable",
		ReadPlist:         readVersion,
	})

	version, err := resolver.Resolve(context.Background())
	if err != nil || version != "1.0.0" {
		t.Fatalf("version = %q, error = %v, want 1.0.0", version, err)
	}
}

func TestVersionResolverFetchesAndCachesHubManifest(t *testing.T) {
	var hits atomic.Int32
	manifestBody := "version: 2.49.1\nfiles:\n  - url: https://example.invalid/app.zip\n"
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			_, _ = writer.Write([]byte(manifestBody))
		}),
	)
	defer server.Close()

	currentTime := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	resolver := NewVersionResolver(VersionResolverOptions{
		PlistPath:   filepath.Join(t.TempDir(), "missing.plist"),
		ManifestURL: server.URL,
		HTTPClient:  server.Client(),
		Now:         func() time.Time { return currentTime },
		CacheTTL:    time.Hour,
	})

	for range 2 {
		version, err := resolver.Resolve(context.Background())
		if err != nil || version != "2.49.1" {
			t.Fatalf("version = %q, err = %v, want 2.49.1", version, err)
		}
	}

	if hits.Load() != 1 {
		t.Fatalf("manifest fetches = %d, want 1", hits.Load())
	}

	manifestBody = "version: 2.10.0\n"
	currentTime = currentTime.Add(2 * time.Hour)
	version, err := resolver.Resolve(context.Background())
	if err != nil || version != DefaultClientVersion {
		t.Fatalf("clamped version = %q, err = %v, want %q", version, err, DefaultClientVersion)
	}

	if hits.Load() != 2 {
		t.Fatalf("manifest fetches after TTL = %d, want 2", hits.Load())
	}
}

func TestVersionResolverFallsBackToDefaultFloorWhenManifestFails(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusServiceUnavailable)
		}),
	)
	defer server.Close()

	resolver := NewVersionResolver(VersionResolverOptions{
		PlistPath:   filepath.Join(t.TempDir(), "missing.plist"),
		ManifestURL: server.URL,
		HTTPClient:  server.Client(),
	})

	version, err := resolver.Resolve(context.Background())
	if err != nil || version != DefaultClientVersion {
		t.Fatalf("version = %q, err = %v, want %q", version, err, DefaultClientVersion)
	}
}
