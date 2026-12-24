package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync"
)

const (
	// DefaultClientVersion is the minimum Antigravity Hub version accepted by
	// Code Assist when local app metadata and manifest lookup are unavailable.
	DefaultClientVersion = "2.42.0"

	projectResponseLimit = 1 << 20
	maxCachedProjects    = 64
	headerAuthorization  = "Authorization"
	headerContentType    = "Content-Type"
	headerUserAgent      = "User-Agent"
)

var (
	errLoadCodeAssistStatus = errors.New("loadCodeAssist returned an error status")
	errNoCodeAssistProject  = errors.New(
		"antigravity account has no Code Assist project; sign in to Antigravity once",
	)
)

// ClientUserAgent builds the User-Agent HTTP header required by Code Assist.
//
// An empty version string defaults to DefaultClientVersion. The header
// records the Antigravity Hub version, operating system, and architecture.
//
// Results:
//   - header: antigravity/hub/<ver> (aidev_client; os_type=...; arch=...).
func ClientUserAgent(version string) string {
	resolved := strings.TrimSpace(version)
	if resolved == "" {
		resolved = DefaultClientVersion
	}

	return fmt.Sprintf(
		"antigravity/hub/%s (aidev_client; os_type=%s; arch=%s)",
		resolved,
		runtime.GOOS,
		runtime.GOARCH,
	)
}

type codeAssistClientMetadata struct {
	IDEType    string `json:"ideType"`
	Platform   string `json:"platform"`
	PluginType string `json:"pluginType"`
}

func defaultCodeAssistMetadata() codeAssistClientMetadata {
	return codeAssistClientMetadata{
		IDEType:    "ANTIGRAVITY",
		Platform:   "PLATFORM_UNSPECIFIED",
		PluginType: "GEMINI",
	}
}

type cloudCompanionProject string

func (project *cloudCompanionProject) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*project = ""

		return nil
	}

	if trimmed[0] == '"' {
		var value string
		if err := json.Unmarshal(trimmed, &value); err != nil {
			slog.Warn("adapter.antigravity.project_decode_string_failed", "err", err)

			return fmt.Errorf("decode cloudaicompanionProject string: %w", err)
		}

		*project = cloudCompanionProject(strings.TrimSpace(value))

		return nil
	}

	var wrapped struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(trimmed, &wrapped); err != nil {
		slog.Warn("adapter.antigravity.project_decode_object_failed", "err", err)

		return fmt.Errorf("decode cloudaicompanionProject object: %w", err)
	}

	*project = cloudCompanionProject(strings.TrimSpace(wrapped.ID))

	return nil
}

// ProjectManager discovers and caches the Code Assist project for each login.
type ProjectManager struct {
	mu          sync.Mutex
	client      *http.Client
	logger      *slog.Logger
	baseURL     string
	override    string
	headersFunc func(context.Context) http.Header
	projects    map[string]string
}

// ProjectManagerOptions configures project discovery.
type ProjectManagerOptions struct {
	HTTPClient  *http.Client
	BaseURL     string
	Project     string
	Logger      *slog.Logger
	HeadersFunc func(context.Context) http.Header
}

// NewProjectManager constructs a Code Assist project resolver.
//
// When Project is empty, the resolver queries loadCodeAssist and caches the
// discovered project per credential fingerprint.
//
// Results:
//   - manager: resolver with the target Code Assist origin and HTTP client.
func NewProjectManager(options ProjectManagerOptions) *ProjectManager {
	client := options.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}

	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}

	baseURL := strings.TrimRight(strings.TrimSpace(options.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://daily-cloudcode-pa.googleapis.com"
	}

	return &ProjectManager{
		mu:          sync.Mutex{},
		client:      client,
		logger:      logger,
		baseURL:     baseURL,
		override:    strings.TrimSpace(options.Project),
		headersFunc: options.HeadersFunc,
		projects:    make(map[string]string),
	}
}

type loadCodeAssistRequest struct {
	Metadata codeAssistClientMetadata `json:"metadata"`
}

type loadCodeAssistResponse struct {
	CloudAICodeProject cloudCompanionProject `json:"cloudaicompanionProject"`
	CurrentTier        *struct {
		ID string `json:"id"`
	} `json:"currentTier"`
}

// Project returns the configured override or discovers the account project.
//
// Discovery caches the project ID by credential fingerprint and rejects
// accounts that lack an active tier or project.
//
// Results:
//   - project ID: configured override or cloudaicompanionProject value.
//   - error: HTTP transport failure, non-2xx status, or missing project.
func (manager *ProjectManager) Project(ctx context.Context, credential Credential) (string, error) {
	if manager.override != "" {
		return manager.override, nil
	}

	manager.mu.Lock()
	defer manager.mu.Unlock()
	fingerprint := strings.TrimSpace(credential.Fingerprint)
	if fingerprint != "" {
		if cached, ok := manager.projects[fingerprint]; ok && cached != "" {
			return cached, nil
		}
	}

	requestBody := loadCodeAssistRequest{Metadata: defaultCodeAssistMetadata()}
	encodedBody, err := json.Marshal(requestBody)
	if err != nil {
		return manager.failed(ctx, fmt.Errorf("encode loadCodeAssist request: %w", err))
	}

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		manager.baseURL+"/v1internal:loadCodeAssist",
		bytes.NewReader(encodedBody),
	)
	if err != nil {
		return manager.failed(ctx, fmt.Errorf("create loadCodeAssist request: %w", err))
	}

	manager.applyProjectHeaders(ctx, request, credential.AccessToken)
	response, err := manager.client.Do(request)
	if err != nil {
		return manager.failed(ctx, fmt.Errorf("call loadCodeAssist: %w", err))
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, projectResponseLimit))
	if err != nil {
		return manager.failed(ctx, fmt.Errorf("read loadCodeAssist response: %w", err))
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		upstream := ParseUpstreamErrorWithHeaders(
			response.StatusCode,
			responseBody,
			response.Header,
		)

		return manager.failed(ctx, fmt.Errorf("%w: %w", errLoadCodeAssistStatus, upstream))
	}

	var result loadCodeAssistResponse
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return manager.failed(ctx, fmt.Errorf("decode loadCodeAssist response: %w", err))
	}

	if result.CurrentTier == nil || result.CloudAICodeProject == "" {
		return manager.failed(ctx, errNoCodeAssistProject)
	}

	discoveredProject := string(result.CloudAICodeProject)
	if fingerprint != "" {
		if len(manager.projects) >= maxCachedProjects {
			clear(manager.projects)
		}

		manager.projects[fingerprint] = discoveredProject
	}

	return discoveredProject, nil
}

func (manager *ProjectManager) applyProjectHeaders(
	ctx context.Context,
	request *http.Request,
	accessToken string,
) {
	if manager.headersFunc != nil {
		for name, values := range manager.headersFunc(ctx) {
			if strings.EqualFold(name, headerAuthorization) ||
				strings.EqualFold(name, headerContentType) {
				continue
			}

			for _, value := range values {
				trimmed := strings.TrimSpace(value)
				if trimmed != "" {
					request.Header.Set(name, trimmed)
				}
			}
		}
	}

	request.Header.Set(headerAuthorization, "Bearer "+accessToken)
	request.Header.Set(headerContentType, "application/json")
	if strings.TrimSpace(request.Header.Get(headerUserAgent)) == "" {
		request.Header.Set(headerUserAgent, ClientUserAgent(DefaultClientVersion))
	}
}

func (manager *ProjectManager) failed(ctx context.Context, err error) (string, error) {
	manager.logger.ErrorContext(
		ctx,
		"adapter.antigravity.project.discovery_failed",
		"concern",
		"adapter.providers.antigravity.request",
		"component",
		"adapter",
		"subcomponent",
		"antigravity_project",
		"err",
		err,
	)

	return "", err
}
