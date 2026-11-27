package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"goodkind.io/clyde/internal/clock"
)

const (
	// DefaultHubManifestURL is the public Antigravity Hub release manifest.
	DefaultHubManifestURL = "https://antigravity-hub-auto-updater-974169037036." +
		"us-central1.run.app/manifest/latest-arm64-mac.yml"

	antigravityInfoPlist    = "/Applications/Antigravity.app/Contents/Info.plist"
	clientVersionTimeout    = 5 * time.Second
	hubManifestTimeout      = 3 * time.Second
	hubManifestCacheTTL     = 6 * time.Hour
	hubManifestFailureRetry = 5 * time.Minute
	hubManifestResponseMax  = 64 << 10
)

var errInstalledVersionEmpty = errors.New("installed Antigravity app version is empty")

// VersionResolverOptions configures lazy Antigravity client version lookup.
type VersionResolverOptions struct {
	ConfiguredVersion string
	PlistPath         string
	ManifestURL       string
	HTTPClient        *http.Client
	ReadPlist         func(string) ([]byte, error)
	Now               func() time.Time
	CacheTTL          time.Duration
}

// VersionResolver resolves and caches the Antigravity Hub client version.
type VersionResolver struct {
	mu            sync.Mutex
	configured    string
	plistPath     string
	manifestURL   string
	httpClient    *http.Client
	readPlist     func(string) ([]byte, error)
	now           func() time.Time
	cacheTTL      time.Duration
	cachedVersion string
	expiresAt     time.Time
}

// NewVersionResolver builds a lazy resolver for the Antigravity Hub version.
//
// Resolution checks the installed macOS app bundle first, then an explicit
// configured version, then the cached Antigravity Hub release manifest.
//
// Results:
//   - resolver: concurrency-safe version resolver that makes no startup calls.
func NewVersionResolver(options VersionResolverOptions) *VersionResolver {
	plistPath := strings.TrimSpace(options.PlistPath)
	if plistPath == "" {
		plistPath = antigravityInfoPlist
	}

	manifestURL := strings.TrimSpace(options.ManifestURL)
	if manifestURL == "" {
		manifestURL = DefaultHubManifestURL
	}

	httpClient := options.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Transport:     nil,
			CheckRedirect: nil,
			Jar:           nil,
			Timeout:       hubManifestTimeout,
		}
	}

	readPlist := options.ReadPlist
	if readPlist == nil {
		readPlist = readPlistVersion
	}

	now := options.Now
	if now == nil {
		now = clock.Now
	}

	cacheTTL := options.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = hubManifestCacheTTL
	}

	return &VersionResolver{
		mu:            sync.Mutex{},
		configured:    strings.TrimSpace(options.ConfiguredVersion),
		plistPath:     plistPath,
		manifestURL:   manifestURL,
		httpClient:    httpClient,
		readPlist:     readPlist,
		now:           now,
		cacheTTL:      cacheTTL,
		cachedVersion: "",
		expiresAt:     time.Time{},
	}
}

// ResolveClientVersion reads the installed Antigravity app version.
//
// When the local app bundle is absent, resolution uses the configured version
// or queries the Antigravity Hub release manifest with a built-in floor.
//
// Results:
//   - version: resolved Antigravity Hub semantic version string.
//   - error: unreadable local Info.plist or empty installed version.
func ResolveClientVersion(fallback string) (string, error) {
	resolver := NewVersionResolver(VersionResolverOptions{
		ConfiguredVersion: fallback,
		PlistPath:         "",
		ManifestURL:       "",
		HTTPClient:        nil,
		ReadPlist:         nil,
		Now:               nil,
		CacheTTL:          0,
	})

	return resolver.Resolve(context.Background())
}

// Resolve returns the active Antigravity Hub client version.
//
// It prefers the installed macOS bundle, then configured version overrides,
// then a cached Antigravity Hub manifest lookup with DefaultClientVersion.
//
// Results:
//   - version: semantic version string suitable for ClientUserAgent.
//   - error: failed stat or read on an existing local Info.plist.
func (resolver *VersionResolver) Resolve(ctx context.Context) (string, error) {
	_, err := os.Stat(resolver.plistPath)
	if err == nil {
		return resolver.readInstalledVersion(ctx)
	}

	if !errors.Is(err, os.ErrNotExist) {
		slog.WarnContext(
			ctx,
			"adapter.antigravity.version_stat_failed",
			"path",
			resolver.plistPath,
			"err",
			err,
		)

		return "", fmt.Errorf("inspect Antigravity app version file: %w", err)
	}

	if resolver.configured != "" {
		return resolver.configured, nil
	}

	return resolver.resolveFromManifest(ctx), nil
}

func (resolver *VersionResolver) readInstalledVersion(ctx context.Context) (string, error) {
	output, err := resolver.readPlist(resolver.plistPath)
	if err != nil {
		slog.WarnContext(
			ctx,
			"adapter.antigravity.version_read_failed",
			"path",
			resolver.plistPath,
			"err",
			err,
		)

		return "", fmt.Errorf("read Antigravity app version: %w", err)
	}

	version := strings.TrimSpace(string(output))
	if version == "" {
		return "", errInstalledVersionEmpty
	}

	return version, nil
}

func (resolver *VersionResolver) resolveFromManifest(ctx context.Context) string {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()

	currentTime := resolver.now()
	if resolver.cachedVersion != "" && currentTime.Before(resolver.expiresAt) {
		return resolver.cachedVersion
	}

	fetched, ok := resolver.fetchManifestVersion(ctx)
	if !ok {
		resolver.cachedVersion = DefaultClientVersion
		resolver.expiresAt = currentTime.Add(hubManifestFailureRetry)

		return resolver.cachedVersion
	}

	resolver.cachedVersion = maxDottedVersion(fetched, DefaultClientVersion)
	resolver.expiresAt = currentTime.Add(resolver.cacheTTL)

	return resolver.cachedVersion
}

func (resolver *VersionResolver) fetchManifestVersion(ctx context.Context) (string, bool) {
	requestCtx, cancel := context.WithTimeout(ctx, hubManifestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodGet,
		resolver.manifestURL,
		nil,
	)
	if err != nil {
		slog.DebugContext(ctx, "adapter.antigravity.manifest_request_failed", "err", err)

		return "", false
	}

	response, err := resolver.httpClient.Do(request)
	if err != nil {
		slog.DebugContext(ctx, "adapter.antigravity.manifest_fetch_failed", "err", err)

		return "", false
	}
	defer response.Body.Close()

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		slog.DebugContext(
			ctx,
			"adapter.antigravity.manifest_status_error",
			"status",
			response.StatusCode,
		)

		return "", false
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, hubManifestResponseMax))
	if err != nil {
		slog.DebugContext(ctx, "adapter.antigravity.manifest_read_failed", "err", err)

		return "", false
	}

	return parseHubManifestVersion(body)
}

func parseHubManifestVersion(body []byte) (string, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		value, found := strings.CutPrefix(line, "version:")
		if !found {
			continue
		}

		cleaned := strings.Trim(strings.TrimSpace(value), `"'`)
		if cleaned != "" {
			return cleaned, true
		}
	}

	return "", false
}

func maxDottedVersion(left string, right string) string {
	if compareDottedVersion(left, right) >= 0 {
		return left
	}

	return right
}

func compareDottedVersion(left string, right string) int {
	leftParts := parseVersionNumbers(left)
	rightParts := parseVersionNumbers(right)
	maxLen := max(len(leftParts), len(rightParts))

	for index := range maxLen {
		leftValue := 0
		if index < len(leftParts) {
			leftValue = leftParts[index]
		}

		rightValue := 0
		if index < len(rightParts) {
			rightValue = rightParts[index]
		}

		if leftValue != rightValue {
			if leftValue > rightValue {
				return 1
			}

			return -1
		}
	}

	return 0
}

func parseVersionNumbers(version string) []int {
	trimmed := strings.TrimSpace(version)
	core, _, _ := strings.Cut(trimmed, "-")
	rawParts := strings.Split(core, ".")
	numbers := make([]int, 0, len(rawParts))

	for _, part := range rawParts {
		parsed, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			break
		}

		numbers = append(numbers, parsed)
	}

	return numbers
}

func readPlistVersion(path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), clientVersionTimeout)
	defer cancel()

	output, err := exec.CommandContext(
		ctx,
		"/usr/bin/plutil",
		"-extract",
		"CFBundleShortVersionString",
		"raw",
		path,
	).Output()
	if err != nil {
		slog.Warn("adapter.antigravity.read_version_failed", "path", path, "err", err)

		return nil, fmt.Errorf("read CFBundleShortVersionString: %w", err)
	}

	return output, nil
}
