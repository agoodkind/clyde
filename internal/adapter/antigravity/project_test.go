package antigravity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProjectManagerDiscoversAndCachesByFingerprint(t *testing.T) {
	var requestCount int
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			requestCount++
			if request.URL.Path != "/v1internal:loadCodeAssist" {
				t.Errorf("path = %q", request.URL.Path)
			}

			if request.Header.Get("Authorization") != "Bearer access-token" {
				t.Errorf("Authorization = %q", request.Header.Get("Authorization"))
			}

			if request.Header.Get("User-Agent") != ClientUserAgent(DefaultClientVersion) {
				t.Errorf(
					"User-Agent = %q, want %q",
					request.Header.Get("User-Agent"),
					ClientUserAgent(DefaultClientVersion),
				)
			}

			var body struct {
				Metadata struct {
					IDEType    string `json:"ideType"`
					Platform   string `json:"platform"`
					PluginType string `json:"pluginType"`
				} `json:"metadata"`
			}
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Errorf("decode request: %v", err)
			}

			if body.Metadata.IDEType != "ANTIGRAVITY" ||
				body.Metadata.Platform != "PLATFORM_UNSPECIFIED" ||
				body.Metadata.PluginType != "GEMINI" {
				t.Errorf("metadata = %+v", body.Metadata)
			}

			if requestCount == 1 {
				_, _ = writer.Write(
					[]byte(
						`{"currentTier":{"id":"free-tier"},"cloudaicompanionProject":"project-123"}`,
					),
				)

				return
			}

			_, _ = writer.Write(
				[]byte(
					`{"currentTier":{"id":"free-tier"},"cloudaicompanionProject":{"id":"project-456"}}`,
				),
			)
		}),
	)
	defer server.Close()
	manager := NewProjectManager(ProjectManagerOptions{
		HTTPClient:  server.Client(),
		BaseURL:     server.URL,
		Project:     "",
		Logger:      nil,
		HeadersFunc: nil,
	})
	credential := Credential{AccessToken: "access-token", Fingerprint: "one"}

	for range 2 {
		project, err := manager.Project(context.Background(), credential)
		if err != nil || project != "project-123" {
			t.Fatalf("Project = %q, %v", project, err)
		}
	}

	if requestCount != 1 {
		t.Fatalf("loadCodeAssist calls = %d, want 1", requestCount)
	}

	credential.Fingerprint = "two"
	project, err := manager.Project(context.Background(), credential)
	if err != nil || project != "project-456" {
		t.Fatalf("Project after fingerprint change = %q, %v", project, err)
	}

	if requestCount != 2 {
		t.Fatalf("loadCodeAssist calls after fingerprint change = %d, want 2", requestCount)
	}
}

func TestProjectManagerAppliesCustomHeaders(t *testing.T) {
	customUA := ClientUserAgent("2.50.0")
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Header.Get("Authorization") != "Bearer real-token" {
				t.Errorf("Authorization = %q", request.Header.Get("Authorization"))
			}

			if request.Header.Get("User-Agent") != customUA {
				t.Errorf("User-Agent = %q, want %q", request.Header.Get("User-Agent"), customUA)
			}

			if request.Header.Get("X-Goog-Api-Client") != "gl-go/1.26.2" {
				t.Errorf("X-Goog-Api-Client = %q", request.Header.Get("X-Goog-Api-Client"))
			}

			_, _ = writer.Write(
				[]byte(
					`{"currentTier":{"id":"free-tier"},"cloudaicompanionProject":"aicode-consumers"}`,
				),
			)
		}),
	)
	defer server.Close()

	manager := NewProjectManager(ProjectManagerOptions{
		HTTPClient: server.Client(),
		BaseURL:    server.URL,
		Project:    "",
		Logger:     nil,
		HeadersFunc: func(context.Context) http.Header {
			headers := make(http.Header)
			headers.Set("Authorization", "Bearer spoofed")
			headers.Set("User-Agent", customUA)
			headers.Set("X-Goog-Api-Client", "gl-go/1.26.2")

			return headers
		},
	})

	project, err := manager.Project(
		context.Background(),
		Credential{AccessToken: "real-token", Fingerprint: "fp"},
	)
	if err != nil || project != "aicode-consumers" {
		t.Fatalf("Project = %q, %v", project, err)
	}
}

func TestProjectManagerOverrideSkipsDiscovery(t *testing.T) {
	manager := NewProjectManager(ProjectManagerOptions{
		HTTPClient:  nil,
		BaseURL:     "",
		Project:     "configured-project",
		Logger:      nil,
		HeadersFunc: nil,
	})
	project, err := manager.Project(context.Background(), Credential{})
	if err != nil || project != "configured-project" {
		t.Fatalf("Project = %q, %v", project, err)
	}
}

func TestProjectManagerRequiresAntigravityOnboarding(t *testing.T) {
	for _, responseBody := range []string{
		`{"cloudaicompanionProject":"project-123"}`,
		`{"currentTier":{"id":"free-tier"}}`,
	} {
		t.Run(
			responseBody,
			func(t *testing.T) {
				server := httptest.NewServer(
					http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
						_, _ = writer.Write([]byte(responseBody))
					}),
				)
				defer server.Close()
				manager := NewProjectManager(ProjectManagerOptions{
					HTTPClient:  server.Client(),
					BaseURL:     server.URL,
					Project:     "",
					Logger:      nil,
					HeadersFunc: nil,
				})
				if _, err := manager.Project(
					context.Background(),
					Credential{Fingerprint: "one"},
				); err == nil {
					t.Fatal("Project succeeded without both currentTier and project")
				}
			},
		)
	}
}
