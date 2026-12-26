package config

import (
	"strings"
)

const defaultAntigravityBaseURL = "https://daily-cloudcode-pa.googleapis.com"

// AdapterAntigravity configures the Antigravity backend.
type AdapterAntigravity struct {
	// Enabled allows model declarations and routes to select Antigravity.
	Enabled bool `json:"enabled,omitempty" toml:"enabled,omitempty"`
	// Transport selects "upstream" (direct Code Assist HTTP) or "cli" (agy acp).
	Transport AdapterTransportMode `json:"transport,omitempty" toml:"transport,omitempty"`
	// CLI configures the local agy CLI worker when Transport is "cli".
	CLI AdapterCLITransportConfig `json:"cli,omitzero" toml:"cli,omitempty"`
	// BaseURL overrides the default Code Assist API origin.
	BaseURL string `json:"baseUrl,omitempty" toml:"base_url,omitempty"`
	// RedirectURI overrides the loopback OAuth callback URL during login.
	RedirectURI string `json:"redirectUri,omitempty" toml:"redirect_uri,omitempty"`
	// CredentialsFile overrides the token file paths Clyde checks after
	// Keychain.
	CredentialsFile string `json:"credentialsFile,omitempty" toml:"credentials_file,omitempty"`
	// Project overrides project discovery.
	Project string `json:"project,omitempty" toml:"project,omitempty"`
	// ClientVersion supplies the version when the local Antigravity app is absent.
	ClientVersion string `json:"clientVersion,omitempty" toml:"client_version,omitempty"`
	// ClientID supplies a literal Google OAuth client ID from local configuration.
	ClientID string `json:"clientId,omitempty" toml:"client_id,omitempty"`
	// ClientIDEnv identifies the environment variable with the OAuth client ID.
	ClientIDEnv string `json:"clientIdEnv,omitempty" toml:"client_id_env,omitempty"`
	// ClientIDFile identifies a file with the OAuth client ID.
	ClientIDFile *string `json:"clientIdFile,omitempty" toml:"client_id_file,omitempty"`
	// ClientSecret supplies a literal from the local configuration.
	ClientSecret string `json:"-" toml:"client_secret,omitempty"`
	// ClientSecretEnv identifies the environment variable with the secret.
	ClientSecretEnv string `json:"clientSecretEnv,omitempty" toml:"client_secret_env,omitempty"`
	// ClientSecretFile identifies a file with the client secret.
	ClientSecretFile *string `json:"clientSecretFile,omitempty" toml:"client_secret_file,omitempty"`
	// Reasoning controls whether Clyde requests reasoning text.
	Reasoning AdapterAntigravityReasoning `json:"reasoning,omitzero" toml:"reasoning,omitempty"`
	// ToolNameMap maps caller tool names to outbound Antigravity tool names.
	// Matched names swap on outbound requests and swap back on streamed tool calls.
	ToolNameMap map[string]string `json:"toolNameMap,omitempty" toml:"tool_name_map,omitempty"`
	// SystemPromptPrefix prepends an Antigravity identity block and wraps
	// caller instructions inside <user_rules> when non-empty.
	SystemPromptPrefix string `json:"systemPromptPrefix,omitempty" toml:"system_prompt_prefix,omitempty"`
	// AICodeBaseURL overrides the aicode.googleapis.com origin for fetchConfig.
	AICodeBaseURL string `json:"aicodeBaseUrl,omitempty" toml:"aicode_base_url,omitempty"`
}

// ResolveOAuthClient reads the configured Google OAuth client values.
//
// Configuration must supply one client ID source and one client secret source.
//
// Results:
//   - client ID and secret: trimmed OAuth client credentials.
//   - error: missing source, conflicting sources, or unreadable secret file.
func (cfg AdapterAntigravity) ResolveOAuthClient() (string, string, error) {
	clientID, err := resolveCredentialSources(
		"adapter.antigravity.client_id",
		strings.TrimSpace(cfg.ClientID),
		cfg.ClientIDEnv,
		cfg.ClientIDFile,
		true,
	)
	if err != nil {
		return "", "", err
	}

	secret, err := resolveCredentialSources(
		"adapter.antigravity.client_secret",
		strings.TrimSpace(cfg.ClientSecret),
		cfg.ClientSecretEnv,
		cfg.ClientSecretFile,
		true,
	)
	if err != nil {
		return "", "", err
	}

	return clientID, secret, nil
}

// ResolvedTransport returns the configured Antigravity transport mode.
//
// Empty values default to AdapterTransportUpstream.
//
// Results:
//   - mode: AdapterTransportCLI or AdapterTransportUpstream.
func (cfg AdapterAntigravity) ResolvedTransport() AdapterTransportMode {
	return ResolveTransportMode(cfg.Transport)
}

// ValidateTransport verifies that the configured transport value is supported.
//
// Unrecognized transport values fail configuration loading loudly.
//
// Results:
//   - error: nil when valid, or an error naming the invalid transport mode.
func (cfg AdapterAntigravity) ValidateTransport() error {
	return ValidateTransportMode("adapter.antigravity.transport", cfg.Transport)
}

// ResolvedBaseURL returns the configured Code Assist origin or default.
//
// An empty BaseURL selects the default Code Assist endpoint.
//
// Results:
//   - configured URL: returned when BaseURL has a non-empty value.
//   - default URL: https://daily-cloudcode-pa.googleapis.com when empty.
func (cfg AdapterAntigravity) ResolvedBaseURL() string {
	if cfg.BaseURL == "" {
		return defaultAntigravityBaseURL
	}

	return cfg.BaseURL
}

// AdapterAntigravityReasoning configures the reasoning content of the response.
type AdapterAntigravityReasoning struct {
	// IncludeThoughts requests plaintext reasoning text. Omitting this field
	// defaults to true so OpenAI endpoints expose readable thinking text.
	IncludeThoughts *bool `json:"includeThoughts,omitempty" toml:"include_thoughts,omitempty"`
}

// ResolvedIncludeThoughts reports whether Antigravity requests plaintext
// reasoning text.
//
// Omitting include_thoughts enables plaintext reasoning by default so OpenAI
// chat and Responses endpoints expose readable thinking text.
//
// Results:
//   - enabled: true when unset, or the explicit configured boolean value.
func (cfg AdapterAntigravityReasoning) ResolvedIncludeThoughts() bool {
	if cfg.IncludeThoughts == nil {
		return true
	}

	return *cfg.IncludeThoughts
}
