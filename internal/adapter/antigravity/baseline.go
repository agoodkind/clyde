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
	cliUserAgentPrefix          = "antigravity/cli/"
	hubUserAgentPrefix          = "antigravity/hub/"
	sharedConsumerPoolExact     = "aicode-consumers"
	sharedConsumerPoolPrefix    = "aicode-"

	userAgentRankOther = 0
	userAgentRankHub   = 1
	userAgentRankCLI   = 2

	wireHeaderUserAgent          = "user-agent"
	wireHeaderGoogAPIClient      = "x-goog-api-client"
	wireHeaderClientMetadata     = "client-metadata"
	wireHeaderGoogUserProject    = "x-goog-user-project"
	wireHeaderAicodeAccountTrack = "x-aicode-account-track"
	wireHeaderContentEncoding    = "content-encoding"

	outboundGoogAPIClient      = "X-Goog-Api-Client"
	outboundClientMetadata     = "Client-Metadata"
	outboundGoogUserProject    = "X-Goog-User-Project"
	outboundAicodeAccountTrack = "X-Aicode-Account-Track"
	outboundContentEncoding    = "Content-Encoding"
	contentEncodingGzip        = "gzip"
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

// WireIdentity stores the projected constant headers, body field names, and
// safe CLI label metadata learned from the daemon-owned Antigravity MITM
// baseline.
type WireIdentity struct {
	Slug               string
	UserAgent          string
	GoogAPIClient      string
	ClientMetadata     string
	GoogUserProject    string
	AicodeAccountTrack string
	ExtraHeaders       map[string]string
	ContentEncoding    string
	BodyFields         []string
	BodyFieldsRequired []string
	HasRequestLabels   bool
	TrajectorySource   string
	ModelEnums         map[string]string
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

	var bestCLI mitm.FlavorShape
	bestCLIUA := ""
	hasCLI := false

	for _, shape := range flavors {
		userAgent := flavorUserAgent(shape)
		if !strings.HasPrefix(userAgent, cliUserAgentPrefix) {
			continue
		}

		if !hasCLI || isBetterCLIFlavor(shape, userAgent, bestCLI, bestCLIUA) {
			bestCLI = shape
			bestCLIUA = userAgent
			hasCLI = true
		}
	}

	if hasCLI {
		return bestCLI, true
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

func flavorUserAgent(shape mitm.FlavorShape) string {
	if value := userAgentHeaderValue(shape); value != "" {
		return value
	}

	return strings.TrimSpace(shape.Signature.UserAgent)
}

func isBetterCLIFlavor(
	candidate mitm.FlavorShape,
	candidateUA string,
	current mitm.FlavorShape,
	currentUA string,
) bool {
	candidateVersion, candidateOK := extractPrefixedVersion(candidateUA, cliUserAgentPrefix)
	currentVersion, currentOK := extractPrefixedVersion(currentUA, cliUserAgentPrefix)

	if candidateOK && currentOK {
		if cmp := compareDottedVersion(candidateVersion, currentVersion); cmp != 0 {
			return cmp > 0
		}
	} else if candidateOK != currentOK {
		return candidateOK
	}

	if candidate.RecordCount != current.RecordCount {
		return candidate.RecordCount > current.RecordCount
	}

	return candidateUA > currentUA
}

func projectAntigravityIdentity(shape mitm.FlavorShape) WireIdentity {
	trajectorySource := learnedTrajectorySource(shape.FeatureVectors)
	modelEnums := learnedModelEnums(shape.FeatureVectors)
	hasLabels := hasNestedBodyField(shape.Body.Fields, "request", "labels") ||
		trajectorySource != "" ||
		len(modelEnums) > 0

	return WireIdentity{
		Slug:               shape.Slug,
		UserAgent:          userAgentHeaderValue(shape),
		GoogAPIClient:      constantHeaderValue(shape, wireHeaderGoogAPIClient),
		ClientMetadata:     constantHeaderValue(shape, wireHeaderClientMetadata),
		GoogUserProject:    constantHeaderValue(shape, wireHeaderGoogUserProject),
		AicodeAccountTrack: constantHeaderValue(shape, wireHeaderAicodeAccountTrack),
		ExtraHeaders:       learnedExtraHeaders(shape),
		ContentEncoding:    constantHeaderValue(shape, wireHeaderContentEncoding),
		BodyFields:         copyStringSlice(shape.Signature.BodyKeys),
		BodyFieldsRequired: requiredBodyFields(shape),
		HasRequestLabels:   hasLabels,
		TrajectorySource:   trajectorySource,
		ModelEnums:         modelEnums,
	}
}

func learnedExtraHeaders(shape mitm.FlavorShape) map[string]string {
	var out map[string]string

	for _, header := range shape.Headers {
		if header.Classification != mitm.HeaderClassConstant ||
			header.Volatile ||
			len(header.ObservedValues) != 1 {
			continue
		}

		lower := strings.ToLower(strings.TrimSpace(header.Name))
		if isReservedOrExplicitWireHeader(lower) {
			continue
		}

		value := strings.TrimSpace(header.ObservedValues[0])
		if value == "" || value == "<redacted>" {
			continue
		}

		if out == nil {
			out = make(map[string]string)
		}

		out[http.CanonicalHeaderKey(lower)] = value
	}

	return out
}

func isReservedOrExplicitWireHeader(lower string) bool {
	switch lower {
	case "",
		"authorization",
		"cookie",
		"host",
		"connection",
		"content-type",
		"content-length",
		"accept-encoding",
		"transfer-encoding",
		wireHeaderUserAgent,
		wireHeaderGoogAPIClient,
		wireHeaderClientMetadata,
		wireHeaderGoogUserProject,
		wireHeaderAicodeAccountTrack,
		wireHeaderContentEncoding:
		return true
	default:
		return false
	}
}

func hasNestedBodyField(fields []mitm.Field, path ...string) bool {
	if len(path) == 0 {
		return false
	}

	current := fields

	for idx, segment := range path {
		matched := false

		for _, field := range current {
			if field.Name != segment {
				continue
			}

			if idx == len(path)-1 {
				return true
			}

			current = field.SubFields
			matched = true

			break
		}

		if !matched {
			return false
		}
	}

	return false
}

func learnedTrajectorySource(vectors []mitm.RequestFeatures) string {
	for _, vector := range vectors {
		if trimmed := strings.TrimSpace(vector.TrajectorySource); trimmed != "" {
			return trimmed
		}
	}

	return ""
}

func learnedModelEnums(vectors []mitm.RequestFeatures) map[string]string {
	var out map[string]string

	for _, vector := range vectors {
		modelID := strings.TrimSpace(vector.ModelID)
		modelEnum := strings.TrimSpace(vector.ModelEnum)
		if modelID == "" || modelEnum == "" {
			continue
		}

		if out == nil {
			out = make(map[string]string)
		}

		if _, exists := out[modelID]; !exists {
			out[modelID] = modelEnum
		}
	}

	return out
}

func userAgentHeaderValue(shape mitm.FlavorShape) string {
	for _, header := range shape.Headers {
		if !strings.EqualFold(header.Name, wireHeaderUserAgent) {
			continue
		}

		if header.Classification == mitm.HeaderClassConstant && len(header.ObservedValues) == 1 {
			return strings.TrimSpace(header.ObservedValues[0])
		}

		if header.Classification == mitm.HeaderClassEnum {
			return selectBestUserAgent(header.ObservedValues)
		}

		return ""
	}

	return ""
}

func selectBestUserAgent(values []string) string {
	best := ""
	hasBest := false

	for _, raw := range values {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}

		if !hasBest || isBetterUserAgent(trimmed, best) {
			best = trimmed
			hasBest = true
		}
	}

	return best
}

func isBetterUserAgent(candidate string, current string) bool {
	candidateRank := userAgentPrefixRank(candidate)
	currentRank := userAgentPrefixRank(current)
	if candidateRank != currentRank {
		return candidateRank > currentRank
	}

	prefix := userAgentPrefixForRank(candidateRank)
	if prefix != "" {
		if cmp, ok := comparePrefixedVersions(candidate, current, prefix); ok && cmp != 0 {
			return cmp > 0
		}
	}

	return candidate > current
}

func userAgentPrefixRank(userAgent string) int {
	switch {
	case strings.HasPrefix(userAgent, cliUserAgentPrefix):
		return userAgentRankCLI
	case strings.HasPrefix(userAgent, hubUserAgentPrefix):
		return userAgentRankHub
	default:
		return userAgentRankOther
	}
}

func userAgentPrefixForRank(rank int) string {
	switch rank {
	case userAgentRankCLI:
		return cliUserAgentPrefix
	case userAgentRankHub:
		return hubUserAgentPrefix
	default:
		return ""
	}
}

func comparePrefixedVersions(left string, right string, prefix string) (int, bool) {
	leftVersion, leftOK := extractPrefixedVersion(left, prefix)
	rightVersion, rightOK := extractPrefixedVersion(right, prefix)
	if !leftOK || !rightOK {
		return 0, false
	}

	return compareDottedVersion(leftVersion, rightVersion), true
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

	if identity.AicodeAccountTrack != "" {
		headers.Set(outboundAicodeAccountTrack, identity.AicodeAccountTrack)
	}

	for name, value := range identity.ExtraHeaders {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			headers.Set(name, trimmed)
		}
	}

	return headers
}

func selectWireUserAgent(baselineUA string, resolvedVersion string) string {
	trimmed := strings.TrimSpace(baselineUA)
	if trimmed == "" {
		return ClientUserAgent(resolvedVersion)
	}

	baselineVersion, ok := extractPrefixedVersion(trimmed, hubUserAgentPrefix)
	if !ok {
		return trimmed
	}

	if compareDottedVersion(baselineVersion, resolvedVersion) >= 0 {
		return trimmed
	}

	return ClientUserAgent(resolvedVersion)
}

func extractPrefixedVersion(userAgent string, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(userAgent), prefix)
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
