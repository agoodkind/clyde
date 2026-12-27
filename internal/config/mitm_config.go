package config

import (
	"fmt"
	"log/slog"
	"slices"
	"time"

	"goodkind.io/clyde/internal/providerid"
)

// MITMConfig configures the local capture proxy and its persistence.
type MITMConfig struct {
	EnabledDefault bool                   `json:"enabledDefault,omitempty" toml:"enabled_default,omitempty"`
	Providers      MITMProviderSet        `json:"providers,omitempty" toml:"providers,omitempty"`
	CaptureDir     string                 `json:"captureDir,omitempty" toml:"capture_dir,omitempty"`
	Capture        MITMCapture            `json:"capture,omitzero" toml:"capture,omitempty"`
	CaptureRules   []MITMCaptureRouteRule `json:"captureRules,omitempty" toml:"capture_rules,omitempty"`
	Drift          MITMDriftConfig        `json:"drift,omitzero" toml:"drift,omitempty"`
	// AgentGateCommand is the Agent Gate executable used to evaluate assistant
	// text. Each provider response adapter encodes feedback in its response format.
	AgentGateCommand string `json:"agentGateCommand,omitempty" toml:"agent_gate_command,omitempty"`
	// ReorientSummaryInjection turns on the compaction split for both the
	// Claude MITM path and the native Codex Responses path. Each path reads the
	// transcript from the intercepted request and opens no transcript file.
	// Default false.
	ReorientSummaryInjection bool `json:"reorientSummaryInjection,omitempty" toml:"reorient_summary_injection,omitempty"`
	// ReorientInjectMaxTokens is the default token budget the Claude split and
	// the native Codex split retain when no `--max-tokens` argument appears in
	// the compaction prompt. Zero uses the split's default.
	ReorientInjectMaxTokens int `json:"reorientInjectMaxTokens,omitempty" toml:"reorient_inject_max_tokens,omitempty"`
	// ReorientInjectContent is the content selection both splits retain when
	// no --only argument or content shortcut follows /compact. It accepts the
	// clyde conversation export --only values. Empty keeps every kind.
	ReorientInjectContent []string `json:"reorientInjectContent,omitempty" toml:"reorient_inject_content,omitempty"`
	// ReorientInjectInstructionsFile is a markdown file both splits append
	// after the injected transcript, inside <compaction-instructions> tags.
	// The split reads the file on every compaction. A relative path resolves
	// against the config directory. Empty appends nothing.
	ReorientInjectInstructionsFile string `json:"reorientInjectInstructionsFile,omitempty" toml:"reorient_inject_instructions_file,omitempty"`
	// Sentinel, when non-empty, enables the MITM hook that scans the latest
	// user message on an intercepted Anthropic /v1/messages request and
	// rewrites the downstream model message to everything after the keyword.
	Sentinel string `json:"sentinel,omitempty" toml:"sentinel,omitempty"`
	// ActualUserSentinel, when non-empty, rewrites the latest user message sent
	// upstream to everything after this keyword. When both Sentinel and
	// ActualUserSentinel appear in order in the latest user message, the text
	// between them becomes the forced downstream reply and the text after
	// ActualUserSentinel becomes the upstream user message.
	ActualUserSentinel string `json:"actualUserSentinel,omitempty" toml:"actual_user_sentinel,omitempty"`
	// App maps each desktop (Electron) client name to its MITM listen endpoint,
	// declared as [mitm.app.<name>] (for example [mitm.app.cursor]). CLI maps
	// each CLI client name, declared as [mitm.cli.<name>] (for example
	// [mitm.cli.claude-code]).
	App map[string]MITMListenerConfig `json:"app,omitempty" toml:"app,omitempty"`
	CLI map[string]MITMListenerConfig `json:"cli,omitempty" toml:"cli,omitempty"`
	// Listeners is the flattened, normalized id->endpoint map derived from App
	// and CLI at load time under a group-qualified id ("app.<name>" /
	// "cli.<name>"); it is not a TOML field. The daemon binds each address, tags
	// every captured exchange with the id, and keys per-listener proxies and
	// reload-inherited file descriptors from this map. An empty App and CLI
	// default to a single "default" listener.
	Listeners map[string]MITMListenerConfig `json:"listeners,omitempty"`
	// CaptureStore configures the shared SQLite store that persists completed
	// MITM exchanges.
	CaptureStore MITMCaptureStoreConfig `json:"captureStore,omitzero" toml:"capture_store,omitempty"`
	CA           MITMCAConfig           `json:"ca,omitzero" toml:"ca,omitempty"`
}

// MITMListenerConfig configures one MITM listen endpoint. ID is the coarse
// client label that tags every captured exchange the listener serves (for
// example "cursor", "claude-code", "codex-cli", "claude-app", "codex-app"). It
// is populated from the [mitm.listeners.<id>] table key at load time and is not
// itself a TOML field.
type MITMListenerConfig struct {
	ID   string `json:"id,omitempty"`
	Host string `json:"host,omitempty" toml:"host,omitempty"`
	Port int    `json:"port,omitempty" toml:"port,omitempty"`
}

// MITMCaptureStoreConfig configures the shared SQLite capture store that
// persists completed MITM exchanges. DBPath defaults to <capture_dir>/capture.db;
// config loading resolves retention defaults and preserves explicit zero limits.
type MITMCaptureStoreConfig struct {
	retentionResolved        bool
	retentionAgePresent      bool
	retentionBytesPresent    bool
	retentionIntervalPresent bool
	DBPath                   string `json:"dbPath,omitempty" toml:"db_path,omitempty"`
	MaxBodyBytes             int    `json:"maxBodyBytes,omitempty" toml:"max_body_bytes,omitempty"`
	// RecordUntil enables exchange recording until this RFC3339 timestamp.
	// An empty or expired timestamp disables exchange recording.
	RecordUntil string `json:"recordUntil,omitempty" toml:"record_until,omitempty"`
	// Redact controls adapter body redaction. The default is true.
	Redact            *bool    `json:"redact,omitempty"            toml:"redact,omitempty"`
	RetentionMaxAge   Duration `json:"retentionMaxAge,omitempty" toml:"retention_max_age,omitempty"`
	RetentionMaxBytes int64    `json:"retentionMaxBytes,omitempty" toml:"retention_max_bytes,omitempty"`
	RetentionInterval Duration `json:"retentionInterval,omitempty" toml:"retention_interval,omitempty"`
}

// RedactionEnabled reports whether the adapter masks sensitive body fields.
//
// Only an explicit false value enables raw bodies.
//
// Example:
//
//	true
func (c MITMCaptureStoreConfig) RedactionEnabled() bool {
	if c.Redact == nil {
		return true
	}

	return *c.Redact
}

// RecordingDeadline parses the absolute exchange-recording expiration.
// An empty value disables recording without disabling baseline storage.
func (c MITMCaptureStoreConfig) RecordingDeadline() (time.Time, error) {
	if c.RecordUntil == "" {
		return time.Time{}, nil
	}

	deadline, err := time.Parse(time.RFC3339, c.RecordUntil)
	if err != nil {
		slog.Warn("config.capture_recording_deadline_invalid", "err", err)
		return time.Time{}, fmt.Errorf("mitm.capture_store.record_until must use RFC3339: %w", err)
	}

	return deadline, nil
}

// MITMCAConfig configures on-disk persistence of the MITM CA.
type MITMCAConfig struct {
	CertPath string `json:"certPath,omitempty" toml:"cert_path,omitempty"`
	KeyPath  string `json:"keyPath,omitempty"  toml:"key_path,omitempty"`
}

// MITMCapture configures rotation of the drift-capture transcript that feeds
// baseline learning. The full request/response exchange store is SQLite and is
// configured under MITMCaptureStoreConfig.
type MITMCapture struct {
	Rotation LoggingRotation `json:"rotation,omitzero" toml:"rotation,omitempty"`
}

// MITMProviderSet is the configured set of provider families routed through
// the capture proxy. The special value "all" enables every provider family.
type MITMProviderSet []string

// MITMProvider is the bounded set of routed upstream provider families a
// capture rule may match. The match input is the routed provider's
// [providerid.Provider] label (see captureRuleMatches), so the valid values
// are exactly the labels [providerid.Parse] accepts. Empty means the rule
// does not constrain by provider.
type MITMProvider string

// IsValid reports whether the provider is empty (unconstrained) or a label
// that [providerid.Parse] resolves to a real provider family.
func (p MITMProvider) IsValid() bool {
	if p == "" {
		return true
	}

	_, ok := providerid.Parse(string(p))

	return ok
}

// MITMHTTPMethod is the bounded set of HTTP request methods a capture rule
// may match. Empty means the rule does not constrain by method. Values are
// normalized to upper case at load.
type MITMHTTPMethod string

const (
	// MITMMethodGet matches HTTP GET requests.
	MITMMethodGet MITMHTTPMethod = "GET"
	// MITMMethodHead matches HTTP HEAD requests.
	MITMMethodHead MITMHTTPMethod = "HEAD"
	// MITMMethodPost matches HTTP POST requests.
	MITMMethodPost MITMHTTPMethod = "POST"
	// MITMMethodPut matches HTTP PUT requests.
	MITMMethodPut MITMHTTPMethod = "PUT"
	// MITMMethodPatch matches HTTP PATCH requests.
	MITMMethodPatch MITMHTTPMethod = "PATCH"
	// MITMMethodDelete matches HTTP DELETE requests.
	MITMMethodDelete MITMHTTPMethod = "DELETE"
	// MITMMethodConnect matches HTTP CONNECT requests.
	MITMMethodConnect MITMHTTPMethod = "CONNECT"
	// MITMMethodOptions matches HTTP OPTIONS requests.
	MITMMethodOptions MITMHTTPMethod = "OPTIONS"
	// MITMMethodTrace matches HTTP TRACE requests.
	MITMMethodTrace MITMHTTPMethod = "TRACE"
)

// IsValid reports whether the method is empty (unconstrained) or one of the
// known HTTP methods.
func (m MITMHTTPMethod) IsValid() bool {
	switch m {
	case "",
		MITMMethodGet,
		MITMMethodHead,
		MITMMethodPost,
		MITMMethodPut,
		MITMMethodPatch,
		MITMMethodDelete,
		MITMMethodConnect,
		MITMMethodOptions,
		MITMMethodTrace:
		return true
	default:
		return false
	}
}

// MITMCaptureRouteRule classifies one captured MITM request into a concern.
type MITMCaptureRouteRule struct {
	Concern             string         `json:"concern" toml:"concern"`
	Provider            MITMProvider   `json:"provider,omitempty" toml:"provider,omitempty"`
	Host                string         `json:"host,omitempty" toml:"host,omitempty"`
	Method              MITMHTTPMethod `json:"method,omitempty" toml:"method,omitempty"`
	PathExact           string         `json:"pathExact,omitempty" toml:"path_exact,omitempty"`
	PathPrefix          string         `json:"pathPrefix,omitempty" toml:"path_prefix,omitempty"`
	PathContains        string         `json:"pathContains,omitempty" toml:"path_contains,omitempty"`
	ContentTypeContains string         `json:"contentTypeContains,omitempty" toml:"content_type_contains,omitempty"`
}

// MITMDriftConfig configures daemon-owned baseline refresh and drift reporting.
type MITMDriftConfig struct {
	Enabled bool `json:"enabled,omitempty" toml:"enabled,omitempty"`
	// Interval is the periodic drift-check tick. It accepts a Go duration
	// string such as "5m" via Duration's TextUnmarshaler; a raw
	// time.Duration field would reject the string form go-toml v2 sees.
	Interval  Duration                        `json:"interval,omitempty" toml:"interval,omitempty"`
	Upstreams map[string]MITMDriftUpstreamCfg `json:"upstreams,omitempty" toml:"upstreams,omitempty"`
}

// MITMDriftUpstreamCfg configures one upstream's daemon-owned baseline refresh.
// The baseline corpus, the current baseline, and the difference matrix all live
// in the shared SQLite capture store, so the only per-upstream knobs are the
// keep filters that scope which captured caller flavor seeds the baseline.
type MITMDriftUpstreamCfg struct {
	IncludeUA       []string `json:"includeUa,omitempty" toml:"include_ua,omitempty"`
	ExcludeUA       []string `json:"excludeUa,omitempty" toml:"exclude_ua,omitempty"`
	RequireBodyKeys []string `json:"requireBodyKeys,omitempty" toml:"require_body_keys,omitempty"`
	ForbidBodyKeys  []string `json:"forbidBodyKeys,omitempty" toml:"forbid_body_keys,omitempty"`
}

// EnabledFor reports whether the configured MITM provider set includes provider.
func (m MITMConfig) EnabledFor(provider string) bool {
	normalizedProvider := normalizeMITMProviderName(provider)
	if !isValidMITMProviderName(normalizedProvider) {
		return false
	}

	providers, err := parseMITMProviders(m.Providers)
	if err != nil {
		return false
	}

	if len(providers) == 1 && providers[0] == mitmProviderAll {
		return true
	}

	return slices.Contains(providers, normalizedProvider)
}
