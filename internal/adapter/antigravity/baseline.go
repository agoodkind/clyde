package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"

	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/slogger"
)

const (
	antigravityWireUpstream     = "antigravity"
	antigravityWireFlavorPrefix = "antigravity"
	hubUserAgentPrefix          = "antigravity/hub/"
	sharedConsumerPoolExact     = "aicode-consumers"
	sharedConsumerPoolPrefix    = "aicode-"

	wireHeaderUserAgent       = "user-agent"
	wireHeaderGoogAPIClient   = "x-goog-api-client"
	wireHeaderClientMetadata  = "client-metadata"
	wireHeaderGoogUserProject = "x-goog-user-project"

	outboundGoogAPIClient   = "X-Goog-Api-Client"
	outboundClientMetadata  = "Client-Metadata"
	outboundGoogUserProject = "X-Goog-User-Project"
)

var (
	// ErrAntigravityBaselineMissing reports that no antigravity wire baseline
	// exists in the capture store yet.
	ErrAntigravityBaselineMissing = errors.New("antigravity wire baseline missing")
	// ErrAntigravityBaselineInvalid reports that the stored antigravity wire
	// baseline could not be parsed or omitted usable flavors.
	ErrAntigravityBaselineInvalid = errors.New("antigravity wire baseline invalid")
)

type antigravityBaselineStore interface {
	CurrentBaseline(ctx context.Context, upstream string) (json.RawMessage, bool, error)
	CurrentBaselineUpdatedAt(ctx context.Context, upstream string) (int64, error)
}

// WireIdentity stores the projected constant headers and body field names
// learned from the daemon-owned Antigravity MITM baseline.
type WireIdentity struct {
	Slug               string
	UserAgent          string
	GoogAPIClient      string
	ClientMetadata     string
	GoogUserProject    string
	BodyFields         []string
	BodyFieldsRequired []string
}

// WireBaselineLoader reads and caches the Antigravity wire baseline keyed by
// its stored update timestamp.
type WireBaselineLoader struct {
	mu       sync.Mutex
	cached   WireIdentity
	cachedAt int64
	cachedOK bool
}

// NewWireBaselineLoader builds an empty Antigravity wire baseline loader.
//
// The loader caches projected identities across requests and re-reads only
// when the capture store baseline timestamp advances.
//
// Results:
//   - loader: concurrency-safe baseline loader ready for Load calls.
func NewWireBaselineLoader() *WireBaselineLoader {
	var zero WireIdentity

	return &WireBaselineLoader{
		mu:       sync.Mutex{},
		cached:   zero,
		cachedAt: 0,
		cachedOK: false,
	}
}

// Load projects the Antigravity flavor from store into a WireIdentity.
//
// Missing or invalid baselines return sentinel errors so callers fall back to
// VersionResolver without blocking requests.
//
// Results:
//   - identity: projected constant headers and body key sets.
//   - error: ErrAntigravityBaselineMissing or ErrAntigravityBaselineInvalid.
func (loader *WireBaselineLoader) Load(
	ctx context.Context,
	store antigravityBaselineStore,
) (WireIdentity, error) {
	var zero WireIdentity
	if store == nil {
		return zero, ErrAntigravityBaselineMissing
	}

	updatedAt, err := store.CurrentBaselineUpdatedAt(ctx, antigravityWireUpstream)
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.wire_baseline.updated_at_failed",
			"concern",
			slogger.ConcernAdapterProviderAntigravityWire,
			"subcomponent",
			"antigravity",
			"err",
			err.Error(),
		)

		return zero, fmt.Errorf("%w: updated_at: %w", ErrAntigravityBaselineInvalid, err)
	}

	if updatedAt == 0 {
		slog.DebugContext(
			ctx,
			"antigravity.wire_baseline.missing",
			"concern",
			slogger.ConcernAdapterProviderAntigravityWire,
			"subcomponent",
			"antigravity",
		)

		return zero, ErrAntigravityBaselineMissing
	}

	loader.mu.Lock()
	defer loader.mu.Unlock()
	if loader.cachedOK && loader.cachedAt == updatedAt {
		return loader.cached, nil
	}

	identity, err := loadAntigravityIdentityFromStore(ctx, store)
	if err != nil {
		return zero, err
	}

	loader.cached = identity
	loader.cachedAt = updatedAt
	loader.cachedOK = true

	return identity, nil
}

func loadAntigravityIdentityFromStore(
	ctx context.Context,
	store antigravityBaselineStore,
) (WireIdentity, error) {
	var zero WireIdentity
	raw, found, err := store.CurrentBaseline(ctx, antigravityWireUpstream)
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.wire_baseline.read_failed",
			"concern",
			slogger.ConcernAdapterProviderAntigravityWire,
			"subcomponent",
			"antigravity",
			"err",
			err.Error(),
		)

		return zero, fmt.Errorf("%w: read: %w", ErrAntigravityBaselineInvalid, err)
	}

	if !found {
		return zero, ErrAntigravityBaselineMissing
	}

	snap, err := mitm.DecodeBaselineSnapshot(raw)
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.wire_baseline.parse_failed",
			"concern",
			slogger.ConcernAdapterProviderAntigravityWire,
			"subcomponent",
			"antigravity",
			"err",
			err.Error(),
		)

		return zero, fmt.Errorf("%w: parse: %w", ErrAntigravityBaselineInvalid, err)
	}

	shape, ok := selectAntigravityFlavor(snap.Flavors)
	if !ok {
		slog.DebugContext(
			ctx,
			"antigravity.wire_baseline.no_flavor",
			"concern",
			slogger.ConcernAdapterProviderAntigravityWire,
			"subcomponent",
			"antigravity",
		)

		return zero, ErrAntigravityBaselineInvalid
	}

	return projectAntigravityIdentity(shape), nil
}

func selectAntigravityFlavor(flavors []mitm.FlavorShape) (mitm.FlavorShape, bool) {
	var zero mitm.FlavorShape
	if len(flavors) == 0 {
		return zero, false
	}

	for _, shape := range flavors {
		if strings.HasPrefix(shape.Slug, antigravityWireFlavorPrefix) {
			return shape, true
		}
	}

	if len(flavors) == 1 {
		return flavors[0], true
	}

	return zero, false
}

func projectAntigravityIdentity(shape mitm.FlavorShape) WireIdentity {
	return WireIdentity{
		Slug:               shape.Slug,
		UserAgent:          constantHeaderValue(shape, wireHeaderUserAgent),
		GoogAPIClient:      constantHeaderValue(shape, wireHeaderGoogAPIClient),
		ClientMetadata:     constantHeaderValue(shape, wireHeaderClientMetadata),
		GoogUserProject:    constantHeaderValue(shape, wireHeaderGoogUserProject),
		BodyFields:         copyStringSlice(shape.Signature.BodyKeys),
		BodyFieldsRequired: requiredBodyFields(shape),
	}
}

func constantHeaderValue(shape mitm.FlavorShape, name string) string {
	for _, header := range shape.Headers {
		if !strings.EqualFold(header.Name, name) {
			continue
		}

		if header.Classification == mitm.HeaderClassConstant && len(header.ObservedValues) == 1 {
			return strings.TrimSpace(header.ObservedValues[0])
		}

		return ""
	}

	return ""
}

func requiredBodyFields(shape mitm.FlavorShape) []string {
	out := make([]string, 0, len(shape.Body.Fields))
	for _, field := range shape.Body.Fields {
		if field.Presence == mitm.HeaderPresenceRequired {
			out = append(out, field.Name)
		}
	}

	sort.Strings(out)
	if len(out) == 0 {
		return nil
	}

	return out
}

func copyStringSlice(input []string) []string {
	if len(input) == 0 {
		return nil
	}

	out := make([]string, len(input))
	copy(out, input)

	return out
}

func mergeWireIdentityHeaders(
	identity WireIdentity,
	resolvedVersion string,
	project string,
) http.Header {
	userAgent := selectWireUserAgent(identity.UserAgent, resolvedVersion)
	headers := CodeAssistHeaders(userAgent)

	if identity.GoogAPIClient != "" {
		headers.Set(outboundGoogAPIClient, identity.GoogAPIClient)
	}

	if identity.ClientMetadata != "" {
		headers.Set(outboundClientMetadata, identity.ClientMetadata)
	}

	if identity.GoogUserProject != "" && !isSharedConsumerProject(project) {
		headers.Set(outboundGoogUserProject, identity.GoogUserProject)
	}

	return headers
}

func selectWireUserAgent(baselineUA string, resolvedVersion string) string {
	trimmed := strings.TrimSpace(baselineUA)
	if trimmed == "" {
		return ClientUserAgent(resolvedVersion)
	}

	baselineVersion, ok := extractHubVersion(trimmed)
	if !ok {
		return trimmed
	}

	if compareDottedVersion(baselineVersion, resolvedVersion) >= 0 {
		return trimmed
	}

	return ClientUserAgent(resolvedVersion)
}

func extractHubVersion(userAgent string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(userAgent), hubUserAgentPrefix)
	if !ok {
		return "", false
	}

	version, _, _ := strings.Cut(rest, " ")
	version = strings.TrimSpace(version)
	if version == "" {
		return "", false
	}

	return version, true
}

func isSharedConsumerProject(project string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(project))
	if trimmed == "" {
		return true
	}

	return trimmed == sharedConsumerPoolExact ||
		strings.HasPrefix(trimmed, sharedConsumerPoolPrefix)
}
