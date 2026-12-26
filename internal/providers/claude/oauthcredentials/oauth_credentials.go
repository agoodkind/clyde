// Package oauthcredentials contains Claude Code OAuth credential store helpers.
package oauthcredentials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Source identifies a local Claude Code credential store.
type Source string

const (
	// SourceKeychain is part of Clyde's typed adapter surface.
	SourceKeychain Source = "keychain"
	// SourceFile is part of Clyde's typed adapter surface.
	SourceFile Source = "credentials_file"
)

// DefaultKeychainService is the macOS service name Claude uses for OAuth tokens.
const DefaultKeychainService = "Claude Code-credentials"

// InferenceScope is the OAuth scope required to issue Claude inference requests.
const InferenceScope = "user:inference"

// Tokens is the claudeAiOauth credential payload written by Claude Code.
type Tokens struct {
	AccessToken      string   `json:"accessToken"`
	RefreshToken     string   `json:"refreshToken"`
	ExpiresAt        int64    `json:"expiresAt"`
	Scopes           []string `json:"scopes,omitempty"`
	SubscriptionType string   `json:"subscriptionType,omitempty"`
	RateLimitTier    string   `json:"rateLimitTier,omitempty"`
}

// Clone returns a deep copy so callers can cache tokens without sharing slices.
func (t *Tokens) Clone() *Tokens {
	if t == nil {
		return nil
	}

	clone := *t
	clone.Scopes = append([]string(nil), t.Scopes...)

	return &clone
}

// HasInferenceScope reports whether tokens are authorized for Claude inference.
// A nil token returns false. Legacy payloads that omit scopes return true for
// backward compatibility.
func HasInferenceScope(tokens *Tokens) bool {
	if tokens == nil {
		return false
	}

	if len(tokens.Scopes) == 0 {
		return true
	}

	return slices.Contains(tokens.Scopes, InferenceScope)
}

// Metadata is safe to log. It never contains token values.
type Metadata struct {
	AccessTokenPresent  bool     `json:"accessTokenPresent"`
	RefreshTokenPresent bool     `json:"refreshTokenPresent"`
	ExpiresAtPresent    bool     `json:"expiresAtPresent"`
	ExpiresAt           int64    `json:"expiresAt"`
	Expired             bool     `json:"expired"`
	HasInferenceScope   bool     `json:"hasInferenceScope"`
	Scopes              []string `json:"scopes,omitempty"`
	Fingerprint         string   `json:"fingerprint,omitempty"`
	FileMtime           int64    `json:"fileMtime,omitempty"`
}

// ReadResult describes one credential source read.
type ReadResult struct {
	Source          Source   `json:"source"`
	KeychainAccount string   `json:"keychainAccount,omitempty"`
	Tokens          *Tokens  `json:"-"`
	Present         bool     `json:"present"`
	Err             error    `json:"-"`
	Metadata        Metadata `json:"metadata"`
}

// Label returns the source with its keychain account, such as "keychain[alice]".
func (r ReadResult) Label() string {
	if r.KeychainAccount == "" {
		return string(r.Source)
	}

	return string(r.Source) + "[" + r.KeychainAccount + "]"
}

// ReadOptions configures Claude Code credential discovery.
type ReadOptions struct {
	CredentialsDir  string
	CredentialsFile string
	KeychainService string
	Platform        string
	Now             time.Time
	KeychainRunner  KeychainCommandRunner
	CurrentUsername func() string
}

// Store reads one Claude OAuth credential source.
type Store interface {
	Source() Source
	Read(ctx context.Context) ReadResult
}

type credentialsDocument struct {
	ClaudeAIOauth *Tokens `json:"claudeAiOauth,omitempty"`
	AccountUUID   string  `json:"accountUuid,omitempty"`
}

// Document is the Claude `.credentials.json` top-level shape: an object with a
// claudeAiOauth key holding the OAuth tokens and an optional accountUuid for
// Clyde-managed named profiles. It is exported so callers outside this package
// can round-trip the on-disk encoding through encoding/json with the typed
// shape rather than hand-rolling the wrapper.
type Document struct {
	ClaudeAIOauth *Tokens `json:"claudeAiOauth,omitempty"`
	AccountUUID   string  `json:"accountUuid,omitempty"`
}

// ReadCandidates reads every configured Claude OAuth credential source.
func ReadCandidates(ctx context.Context, options ReadOptions) []ReadResult {
	options = normalizeReadOptions(options)
	stores := credentialStores(options)

	results := make([]ReadResult, len(stores))

	var wait sync.WaitGroup

	for index, store := range stores {
		wait.Go(func() {
			results[index] = readStore(ctx, store)
		})
	}

	wait.Wait()

	return results
}

func readStore(ctx context.Context, store Store) ReadResult {
	if ctx.Err() != nil {
		return ReadResult{
			Source:          store.Source(),
			KeychainAccount: "",
			Err:             ctx.Err(),
			Tokens:          nil,
			Present:         false,
			Metadata: Metadata{
				AccessTokenPresent:  false,
				RefreshTokenPresent: false,
				ExpiresAtPresent:    false,
				ExpiresAt:           0,
				Expired:             false,
				HasInferenceScope:   false,
				Scopes:              nil,
				Fingerprint:         "",
				FileMtime:           0,
			},
		}
	}

	return store.Read(ctx)
}

// NewMetadata builds safe metadata for a token payload.
func NewMetadata(tokens *Tokens, now time.Time, fileMtime int64) Metadata {
	return newMetadata(tokens, now, fileMtime, time.Now)
}

func newMetadata(
	tokens *Tokens,
	now time.Time,
	fileMtime int64,
	nowFunc func() time.Time,
) Metadata {
	if now.IsZero() {
		now = nowFunc()
	}

	metadata := Metadata{
		FileMtime:           fileMtime,
		AccessTokenPresent:  false,
		RefreshTokenPresent: false,
		ExpiresAtPresent:    false,
		ExpiresAt:           0,
		Expired:             false,
		HasInferenceScope:   false,
		Scopes:              nil,
		Fingerprint:         "",
	}
	if tokens == nil {
		return metadata
	}

	metadata.AccessTokenPresent = tokens.AccessToken != ""
	metadata.RefreshTokenPresent = tokens.RefreshToken != ""
	metadata.ExpiresAtPresent = tokens.ExpiresAt != 0
	metadata.ExpiresAt = tokens.ExpiresAt
	metadata.Expired = tokensExpiredAt(tokens, now)
	metadata.HasInferenceScope = HasInferenceScope(tokens)
	metadata.Scopes = append([]string(nil), tokens.Scopes...)
	metadata.Fingerprint = Fingerprint(tokens)

	return metadata
}

// Fingerprint returns a stable, non-secret fingerprint for diagnostics.
func Fingerprint(tokens *Tokens) string {
	if tokens == nil {
		return ""
	}

	scopes := append([]string(nil), tokens.Scopes...)
	sort.Strings(scopes)
	hash := sha256.New()
	writeHashPart(hash, tokens.AccessToken)
	writeHashPart(hash, tokens.RefreshToken)
	writeHashPart(hash, strconv.FormatInt(tokens.ExpiresAt, 10))
	writeHashPart(hash, strings.Join(scopes, " "))
	writeHashPart(hash, tokens.SubscriptionType)
	writeHashPart(hash, tokens.RateLimitTier)

	return hex.EncodeToString(hash.Sum(nil))[:16]
}

func normalizeReadOptions(options ReadOptions) ReadOptions {
	return normalizeReadOptionsWithClock(options, time.Now)
}

// ResolveDirectory returns the configured credential directory, or the Claude
// default under home. It expands a leading ~/ against home and reads no ambient
// environment; callers choose whether an environment override applies.
func ResolveDirectory(home, configured string) string {
	if configured == "" {
		return filepath.Join(home, ".claude")
	}

	if configured == "~" {
		return filepath.Clean(home)
	}

	if relative, ok := strings.CutPrefix(configured, "~/"); ok {
		return filepath.Join(home, relative)
	}

	return filepath.Clean(configured)
}

// ResolveConfigFilePath returns the Claude config file path for configuredDir,
// defaulting to ~/.claude.json when configuredDir is empty.
func ResolveConfigFilePath(home, configuredDir string) string {
	trimmed := strings.TrimSpace(configuredDir)
	if trimmed == "" {
		return filepath.Join(home, ".claude.json")
	}

	return filepath.Join(ResolveDirectory(home, trimmed), ".claude.json")
}

// KeychainServiceForConfigDir returns the macOS Keychain service name scoped to
// configuredDir when non-empty, or baseService unchanged when empty.
func KeychainServiceForConfigDir(baseService, home, configuredDir string) string {
	service := strings.TrimSpace(baseService)
	trimmedDir := strings.TrimSpace(configuredDir)
	if service == "" || trimmedDir == "" {
		return service
	}

	dir := ResolveDirectory(home, trimmedDir)
	sum := sha256.Sum256([]byte(dir))

	return service + "-" + hex.EncodeToString(sum[:])[:8]
}

func normalizeReadOptionsWithClock(options ReadOptions, nowFunc func() time.Time) ReadOptions {
	if options.CredentialsDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			options.CredentialsDir = ResolveDirectory(home, "")
		}
	}

	if options.Platform == "" {
		options.Platform = runtime.GOOS
	}

	if options.Now.IsZero() {
		options.Now = nowFunc()
	}

	return options
}

func credentialStores(options ReadOptions) []Store {
	if trimmedFile := strings.TrimSpace(options.CredentialsFile); trimmedFile != "" {
		return []Store{
			fileStore{
				credentialsDir:  "",
				credentialsFile: trimmedFile,
				now:             options.Now,
			},
		}
	}

	if options.Platform == "darwin" && options.KeychainService != "" {
		accounts := []string{""}
		if username := currentKeychainUsername(options); username != "" {
			accounts = []string{username, ""}
		}

		stores := make([]Store, 0, len(accounts))
		for _, account := range accounts {
			stores = append(
				stores,
				keychainStore{
					keychainService: options.KeychainService,
					account:         account,
					now:             options.Now,
					run:             options.KeychainRunner,
				},
			)
		}

		return stores
	}

	return []Store{
		fileStore{
			credentialsDir:  options.CredentialsDir,
			credentialsFile: "",
			now:             options.Now,
		},
	}
}

func currentKeychainUsername(options ReadOptions) string {
	lookup := options.CurrentUsername
	if lookup == nil {
		lookup = osUsername
	}

	return strings.TrimSpace(lookup())
}

func osUsername() string {
	current, err := user.Current()
	if err != nil {
		slog.Warn(
			"oauthcredentials.keychain.user_lookup_failed",
			"concern",
			"providers.claude.oauth",
			"component",
			"oauthcredentials",
			"err",
			err,
		)

		return ""
	}

	return current.Username
}

func parseBlob(data []byte, now time.Time, fileMtime int64) (*Tokens, Metadata, error) {
	var document credentialsDocument
	if err := json.Unmarshal(data, &document); err != nil {
		slog.Warn(
			"providers.claude.oauth.parse_blob_failed",
			"concern",
			"providers.claude.oauth",
			"err",
			err,
		)

		return nil, Metadata{
			FileMtime:           fileMtime,
			AccessTokenPresent:  false,
			RefreshTokenPresent: false,
			ExpiresAtPresent:    false,
			ExpiresAt:           0,
			Expired:             false,
			HasInferenceScope:   false,
			Scopes:              nil,
			Fingerprint:         "",
		}, fmt.Errorf("unmarshal credentials: %w", err)
	}

	if document.ClaudeAIOauth == nil {
		return nil, Metadata{
			FileMtime:           fileMtime,
			AccessTokenPresent:  false,
			RefreshTokenPresent: false,
			ExpiresAtPresent:    false,
			ExpiresAt:           0,
			Expired:             false,
			HasInferenceScope:   false,
			Scopes:              nil,
			Fingerprint:         "",
		}, nil
	}

	tokens := document.ClaudeAIOauth.Clone()
	metadata := NewMetadata(tokens, now, fileMtime)

	return tokens, metadata, nil
}

func tokensExpiredAt(tokens *Tokens, now time.Time) bool {
	if tokens == nil || tokens.AccessToken == "" {
		return true
	}

	if tokens.ExpiresAt == 0 {
		return false
	}

	return !now.Before(time.UnixMilli(tokens.ExpiresAt))
}

func writeHashPart(hash interface{ Write([]byte) (int, error) }, value string) {
	_, _ = hash.Write([]byte(strconv.Itoa(len(value))))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(value))
	_, _ = hash.Write([]byte{0})
}
