package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/providers/claude/oauthcredentials"
)

func newIPv6TestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()

	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("listen [::1]:0: %v", err)
	}

	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return server
}

func writeNamedProfileFixture(
	t *testing.T,
	stateDir string,
	profile authprofile.ProfileID,
	doc oauthcredentials.Document,
) string {
	t.Helper()

	path, err := oauthcredentials.WriteProfileDocument(stateDir, profile, &doc)
	if err != nil {
		t.Fatalf("WriteProfileDocument(%s): %v", profile, err)
	}

	return path
}

func readNamedProfileFixture(t *testing.T, path string) oauthcredentials.Document {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read profile file %s: %v", path, err)
	}

	var doc oauthcredentials.Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal profile file %s: %v", path, err)
	}

	return doc
}

type capturedOAuthRefreshRequest struct {
	GrantType    string `json:"grant_type"`
	RefreshToken string `json:"refresh_token"`
	ClientID     string `json:"client_id"`
	Scope        string `json:"scope"`
}

func TestAuthManagerProactiveRefreshExchangesAndPersistsNamedProfile(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	var postCount atomic.Int32
	var captured capturedOAuthRefreshRequest

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postCount.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}

		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Errorf("decode refresh request: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
			AccessToken:  "access-rotated",
			RefreshToken: "refresh-rotated",
			ExpiresIn:    3600,
			Scope:        "user:profile user:inference",
		})
	})
	server := newIPv6TestServer(t, handler)

	stateDir := t.TempDir()
	initialDoc := oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:      "access-expired",
			RefreshToken:     "refresh-original",
			ExpiresAt:        fixedNow.Add(-5 * time.Minute).UnixMilli(),
			Scopes:           []string{"user:profile", "user:inference"},
			SubscriptionType: "max",
			RateLimitTier:    "default_claude_max_20x",
		},
		AccountUUID: "acct-work-123",
	}
	profilePath := writeNamedProfileFixture(t, stateDir, "work", initialDoc)

	t.Setenv(OAuthRefreshEndpointEnvVar, server.URL)

	mgr, err := NewProfileAuthManager(config.AdapterOAuth{}, stateDir, "work")
	if err != nil {
		t.Fatalf("NewProfileAuthManager: %v", err)
	}

	mgr.httpClient = server.Client()
	mgr.now = func() time.Time { return fixedNow }

	got, err := mgr.Token(t.Context())
	if err != nil {
		t.Fatalf("Token err = %v", err)
	}

	if got != "access-rotated" {
		t.Fatalf("Token = %q, want access-rotated", got)
	}

	if postCount.Load() != 1 {
		t.Fatalf("postCount = %d, want 1", postCount.Load())
	}

	if captured.GrantType != "refresh_token" {
		t.Errorf("grant_type = %q, want refresh_token", captured.GrantType)
	}

	if captured.RefreshToken != "refresh-original" {
		t.Errorf("refresh_token = %q, want refresh-original", captured.RefreshToken)
	}

	if captured.ClientID != DefaultOAuthClientID {
		t.Errorf("client_id = %q, want %q", captured.ClientID, DefaultOAuthClientID)
	}

	if captured.Scope != "user:profile user:inference" {
		t.Errorf("scope = %q, want %q", captured.Scope, "user:profile user:inference")
	}

	persisted := readNamedProfileFixture(t, profilePath)
	if persisted.AccountUUID != "acct-work-123" {
		t.Errorf("persisted AccountUUID = %q, want acct-work-123", persisted.AccountUUID)
	}

	if persisted.ClaudeAIOauth == nil {
		t.Fatalf("persisted ClaudeAIOauth is nil")
	}

	if persisted.ClaudeAIOauth.AccessToken != "access-rotated" {
		t.Errorf(
			"persisted AccessToken = %q, want access-rotated",
			persisted.ClaudeAIOauth.AccessToken,
		)
	}

	if persisted.ClaudeAIOauth.RefreshToken != "refresh-rotated" {
		t.Errorf(
			"persisted RefreshToken = %q, want refresh-rotated",
			persisted.ClaudeAIOauth.RefreshToken,
		)
	}

	wantExpiry := fixedNow.Add(3600 * time.Second).UnixMilli()
	if persisted.ClaudeAIOauth.ExpiresAt != wantExpiry {
		t.Errorf("persisted ExpiresAt = %d, want %d", persisted.ClaudeAIOauth.ExpiresAt, wantExpiry)
	}

	if !slices.Equal(persisted.ClaudeAIOauth.Scopes, []string{"user:profile", "user:inference"}) {
		t.Errorf(
			"persisted Scopes = %v, want [user:profile user:inference]",
			persisted.ClaudeAIOauth.Scopes,
		)
	}

	if persisted.ClaudeAIOauth.SubscriptionType != "max" {
		t.Errorf(
			"persisted SubscriptionType = %q, want max",
			persisted.ClaudeAIOauth.SubscriptionType,
		)
	}

	if persisted.ClaudeAIOauth.RateLimitTier != "default_claude_max_20x" {
		t.Errorf(
			"persisted RateLimitTier = %q, want default_claude_max_20x",
			persisted.ClaudeAIOauth.RateLimitTier,
		)
	}

	info, statErr := os.Stat(profilePath)
	if statErr != nil {
		t.Fatalf("stat profile file: %v", statErr)
	}

	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("profile file mode = %o, want 0600", perm)
	}

	// Second call must serve the refreshed token without another POST.
	second, err := mgr.Token(t.Context())
	if err != nil {
		t.Fatalf("second Token err = %v", err)
	}

	if second != "access-rotated" {
		t.Fatalf("second Token = %q, want access-rotated", second)
	}

	if postCount.Load() != 1 {
		t.Fatalf("postCount after second Token = %d, want 1", postCount.Load())
	}
}

func TestAuthManagerForceRefreshExchangesAndPersistsOn401(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	var postCount atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// Omit refresh_token and scope to verify retention of previous values.
		_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
			AccessToken:  "access-after-401",
			RefreshToken: "",
			ExpiresIn:    1800,
			Scope:        "",
		})
	})
	server := newIPv6TestServer(t, handler)

	stateDir := t.TempDir()
	initialDoc := oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:  "access-revoked-early",
			RefreshToken: "refresh-keep",
			ExpiresAt:    fixedNow.Add(time.Hour).UnixMilli(),
			Scopes:       []string{"user:inference"},
		},
		AccountUUID: "acct-team-456",
	}
	profilePath := writeNamedProfileFixture(t, stateDir, "team", initialDoc)

	t.Setenv(OAuthRefreshEndpointEnvVar, server.URL)

	mgr, err := NewProfileAuthManager(config.AdapterOAuth{}, stateDir, "team")
	if err != nil {
		t.Fatalf("NewProfileAuthManager: %v", err)
	}

	mgr.httpClient = server.Client()
	mgr.now = func() time.Time { return fixedNow }

	initial, err := mgr.Token(t.Context())
	if err != nil || initial != "access-revoked-early" {
		t.Fatalf("initial Token = (%q, %v), want access-revoked-early", initial, err)
	}

	mgr.RejectToken(t.Context(), initial)

	refreshed, err := mgr.ForceRefresh(t.Context())
	if err != nil {
		t.Fatalf("ForceRefresh err = %v", err)
	}

	if refreshed != "access-after-401" {
		t.Fatalf("ForceRefresh = %q, want access-after-401", refreshed)
	}

	if postCount.Load() != 1 {
		t.Fatalf("postCount = %d, want 1", postCount.Load())
	}

	persisted := readNamedProfileFixture(t, profilePath)
	if persisted.ClaudeAIOauth == nil {
		t.Fatalf("persisted ClaudeAIOauth is nil")
	}

	if persisted.ClaudeAIOauth.AccessToken != "access-after-401" {
		t.Errorf(
			"persisted AccessToken = %q, want access-after-401",
			persisted.ClaudeAIOauth.AccessToken,
		)
	}

	if persisted.ClaudeAIOauth.RefreshToken != "refresh-keep" {
		t.Errorf(
			"persisted RefreshToken = %q, want refresh-keep (retained when omitted)",
			persisted.ClaudeAIOauth.RefreshToken,
		)
	}

	if !slices.Equal(persisted.ClaudeAIOauth.Scopes, []string{"user:inference"}) {
		t.Errorf("persisted Scopes = %v, want [user:inference]", persisted.ClaudeAIOauth.Scopes)
	}

	if persisted.AccountUUID != "acct-team-456" {
		t.Errorf("persisted AccountUUID = %q, want acct-team-456", persisted.AccountUUID)
	}
}

func TestAuthManagerRefreshRaceRecoverySkipsDuplicatePost(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	var postCount atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	server := newIPv6TestServer(t, handler)

	stateDir := t.TempDir()
	initialDoc := oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:  "access-stale",
			RefreshToken: "refresh-stale",
			ExpiresAt:    fixedNow.Add(-5 * time.Minute).UnixMilli(),
			Scopes:       []string{oauthcredentials.InferenceScope},
		},
		AccountUUID: "acct-race",
	}
	profilePath := writeNamedProfileFixture(t, stateDir, "work", initialDoc)

	t.Setenv(OAuthRefreshEndpointEnvVar, server.URL)

	mgr, err := NewProfileAuthManager(config.AdapterOAuth{}, stateDir, "work")
	if err != nil {
		t.Fatalf("NewProfileAuthManager: %v", err)
	}

	mgr.httpClient = server.Client()
	mgr.now = func() time.Time { return fixedNow }

	// Hold the cross-process lock to simulate a peer process refreshing first.
	peerLock := flock.New(mgr.lockPath)
	locked, lockErr := peerLock.TryLock()
	if lockErr != nil || !locked {
		t.Fatalf("peer TryLock = (%v, %v), want (true, nil)", locked, lockErr)
	}

	type tokenResult struct {
		token string
		err   error
	}

	done := make(chan tokenResult, 1)
	go func() {
		tok, tokErr := mgr.Token(t.Context())
		done <- tokenResult{token: tok, err: tokErr}
	}()

	// Simulate the peer persisting a fresh rotated token before unlocking.
	time.Sleep(150 * time.Millisecond)
	peerDoc := &oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:  "access-peer-refreshed",
			RefreshToken: "refresh-peer-rotated",
			ExpiresAt:    fixedNow.Add(time.Hour).UnixMilli(),
			Scopes:       []string{oauthcredentials.InferenceScope},
		},
		AccountUUID: "acct-race",
	}
	if err := oauthcredentials.WriteProfileFile(profilePath, peerDoc); err != nil {
		_ = peerLock.Unlock()
		t.Fatalf("peer WriteProfileFile: %v", err)
	}

	if err := peerLock.Unlock(); err != nil {
		t.Fatalf("peer Unlock: %v", err)
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("Token err = %v", res.err)
	}

	if res.token != "access-peer-refreshed" {
		t.Fatalf("Token = %q, want access-peer-refreshed", res.token)
	}

	if postCount.Load() != 0 {
		t.Fatalf("postCount = %d, want 0 when peer already refreshed", postCount.Load())
	}
}

func TestAuthManagerRefreshPermanentFailureReturnsActionableError(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run(
		"400_invalid_grant_is_permanent",
		func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				body := `{"error":"invalid_grant","error_description":"refresh token revoked"}`
				_, _ = w.Write([]byte(body))
			})
			server := newIPv6TestServer(t, handler)

			stateDir := t.TempDir()
			initialDoc := oauthcredentials.Document{
				ClaudeAIOauth: &oauthcredentials.Tokens{
					AccessToken:  "access-expired",
					RefreshToken: "refresh-revoked",
					ExpiresAt:    fixedNow.Add(-time.Minute).UnixMilli(),
					Scopes:       []string{oauthcredentials.InferenceScope},
				},
			}
			writeNamedProfileFixture(t, stateDir, "work", initialDoc)

			t.Setenv(OAuthRefreshEndpointEnvVar, server.URL)

			mgr, err := NewProfileAuthManager(config.AdapterOAuth{}, stateDir, "work")
			if err != nil {
				t.Fatalf("NewProfileAuthManager: %v", err)
			}

			mgr.httpClient = server.Client()
			mgr.now = func() time.Time { return fixedNow }

			_, err = mgr.Token(t.Context())
			if err == nil {
				t.Fatal("Token err = nil, want *AuthRefreshError")
			}

			if !IsPermanentRefreshFailure(err) {
				t.Fatalf("IsPermanentRefreshFailure(%v) = false, want true", err)
			}

			var refreshErr *AuthRefreshError
			if !errors.As(err, &refreshErr) {
				t.Fatalf("err = %T (%v), want *AuthRefreshError", err, err)
			}

			if refreshErr.Status != http.StatusBadRequest {
				t.Errorf("Status = %d, want 400", refreshErr.Status)
			}

			if refreshErr.Code != "invalid_grant" {
				t.Errorf("Code = %q, want invalid_grant", refreshErr.Code)
			}
		},
	)

	t.Run(
		"503_service_unavailable_is_transient",
		func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("upstream temporarily unavailable"))
			})
			server := newIPv6TestServer(t, handler)

			stateDir := t.TempDir()
			initialDoc := oauthcredentials.Document{
				ClaudeAIOauth: &oauthcredentials.Tokens{
					AccessToken:  "access-expired",
					RefreshToken: "refresh-ok",
					ExpiresAt:    fixedNow.Add(-time.Minute).UnixMilli(),
					Scopes:       []string{oauthcredentials.InferenceScope},
				},
			}
			writeNamedProfileFixture(t, stateDir, "work", initialDoc)

			t.Setenv(OAuthRefreshEndpointEnvVar, server.URL)

			mgr, err := NewProfileAuthManager(config.AdapterOAuth{}, stateDir, "work")
			if err != nil {
				t.Fatalf("NewProfileAuthManager: %v", err)
			}

			mgr.httpClient = server.Client()
			mgr.now = func() time.Time { return fixedNow }

			_, err = mgr.Token(t.Context())
			if err == nil {
				t.Fatal("Token err = nil, want *AuthRefreshError")
			}

			if IsPermanentRefreshFailure(err) {
				t.Fatalf("IsPermanentRefreshFailure(%v) = true, want false for 503", err)
			}

			var refreshErr *AuthRefreshError
			if !errors.As(err, &refreshErr) {
				t.Fatalf("err = %T (%v), want *AuthRefreshError", err, err)
			}

			if refreshErr.Status != http.StatusServiceUnavailable {
				t.Errorf("Status = %d, want 503", refreshErr.Status)
			}
		},
	)
}

func newReadOnlyProfileRefreshFixture(
	t *testing.T,
	server *httptest.Server,
	now func() time.Time,
	initialDoc oauthcredentials.Document,
) (*AuthManager, string, string) {
	t.Helper()
	stateDir := t.TempDir()
	profilePath := writeNamedProfileFixture(t, stateDir, "work", initialDoc)
	t.Setenv(OAuthRefreshEndpointEnvVar, server.URL)

	mgr, err := NewProfileAuthManager(config.AdapterOAuth{}, stateDir, "work")
	if err != nil {
		t.Fatalf("NewProfileAuthManager: %v", err)
	}

	mgr.httpClient = server.Client()
	mgr.now = now
	if err := os.WriteFile(mgr.lockPath, nil, 0o600); err != nil {
		t.Fatalf("pre-create lock file: %v", err)
	}

	parentDir := filepath.Dir(profilePath)
	if err := os.Chmod(parentDir, 0o500); err != nil {
		t.Fatalf("chmod read-only: %v", err)
	}

	t.Cleanup(func() { _ = os.Chmod(parentDir, 0o700) })

	return mgr, profilePath, parentDir
}

func TestAuthManagerRefreshSaveFailureKeepsInMemoryToken(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	var postCount atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
			AccessToken:  "access-in-memory-only",
			RefreshToken: "refresh-rotated-in-memory",
			ExpiresIn:    3600,
			Scope:        oauthcredentials.InferenceScope,
		})
	})
	server := newIPv6TestServer(t, handler)

	initialDoc := oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:  "access-expired",
			RefreshToken: "refresh-original",
			ExpiresAt:    fixedNow.Add(-5 * time.Minute).UnixMilli(),
			Scopes:       []string{oauthcredentials.InferenceScope},
		},
		AccountUUID: "acct-readonly",
	}
	mgr, profilePath, _ := newReadOnlyProfileRefreshFixture(
		t,
		server,
		func() time.Time { return fixedNow },
		initialDoc,
	)

	got, err := mgr.Token(t.Context())
	if err != nil {
		t.Fatalf("Token err = %v, want rotated token despite save failure", err)
	}

	if got != "access-in-memory-only" {
		t.Fatalf("Token = %q, want access-in-memory-only", got)
	}

	// Verify the rotated token remains cached in memory on subsequent calls.
	cached, err := mgr.Token(t.Context())
	if err != nil {
		t.Fatalf("second Token err = %v", err)
	}

	if cached != "access-in-memory-only" {
		t.Fatalf("second Token = %q, want access-in-memory-only", cached)
	}

	if postCount.Load() != 1 {
		t.Fatalf("postCount = %d, want 1", postCount.Load())
	}

	// Disk file must still contain the original expired token since save failed.
	onDisk := readNamedProfileFixture(t, profilePath)
	if onDisk.ClaudeAIOauth == nil || onDisk.ClaudeAIOauth.AccessToken != "access-expired" {
		t.Fatalf("on-disk AccessToken = %+v, want access-expired unchanged", onDisk.ClaudeAIOauth)
	}
}

func TestAuthManagerUnsavedRotatedRefreshTokenSurvivesSubsequentRefresh(t *testing.T) {
	currentNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	var (
		mu             sync.Mutex
		seenRefreshTok []string
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedOAuthRefreshRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode refresh request: %v", err)
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		mu.Lock()
		seenRefreshTok = append(seenRefreshTok, req.RefreshToken)
		callNum := len(seenRefreshTok)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch callNum {
		case 1:
			_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
				AccessToken:  "access-rotated-1",
				RefreshToken: "refresh-rotated-1",
				ExpiresIn:    3600,
				Scope:        oauthcredentials.InferenceScope,
			})
		case 2:
			_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
				AccessToken:  "access-rotated-2",
				RefreshToken: "refresh-rotated-2",
				ExpiresIn:    3600,
				Scope:        oauthcredentials.InferenceScope,
			})
		default:
			_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
				AccessToken:  "access-rotated-3",
				RefreshToken: "refresh-rotated-3",
				ExpiresIn:    3600,
				Scope:        oauthcredentials.InferenceScope,
			})
		}
	})
	server := newIPv6TestServer(t, handler)

	initialDoc := oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:  "access-expired",
			RefreshToken: "refresh-original",
			ExpiresAt:    currentNow.Add(-5 * time.Minute).UnixMilli(),
			Scopes:       []string{oauthcredentials.InferenceScope},
		},
		AccountUUID: "acct-unsaved-rotate",
	}
	mgr, profilePath, parentDir := newReadOnlyProfileRefreshFixture(
		t,
		server,
		func() time.Time { return currentNow },
		initialDoc,
	)

	// First refresh rotates refresh_token to refresh-rotated-1, but disk save fails.
	tok1, err := mgr.Token(t.Context())
	if err != nil {
		t.Fatalf("first Token err = %v", err)
	}

	if tok1 != "access-rotated-1" {
		t.Fatalf("first Token = %q, want access-rotated-1", tok1)
	}

	// Reject and ForceRefresh while disk is still read-only: must send refresh-rotated-1.
	mgr.RejectToken(t.Context(), tok1)

	tok2, err := mgr.ForceRefresh(t.Context())
	if err != nil {
		t.Fatalf("ForceRefresh err = %v", err)
	}

	if tok2 != "access-rotated-2" {
		t.Fatalf("ForceRefresh = %q, want access-rotated-2", tok2)
	}

	// Restore directory permissions and expire tok2: next refresh must send refresh-rotated-2,
	// persist to disk, and clear the unsaved state.
	if err := os.Chmod(parentDir, 0o700); err != nil {
		t.Fatalf("chmod writable: %v", err)
	}

	currentNow = currentNow.Add(2 * time.Hour)

	tok3, err := mgr.Token(t.Context())
	if err != nil {
		t.Fatalf("third Token err = %v", err)
	}

	if tok3 != "access-rotated-3" {
		t.Fatalf("third Token = %q, want access-rotated-3", tok3)
	}

	if mgr.unsaved != nil {
		t.Fatalf("mgr.unsaved = %+v, want nil after successful save", mgr.unsaved)
	}

	mu.Lock()
	gotRefreshTokens := slices.Clone(seenRefreshTok)
	mu.Unlock()

	wantRefreshTokens := []string{"refresh-original", "refresh-rotated-1", "refresh-rotated-2"}
	if !slices.Equal(gotRefreshTokens, wantRefreshTokens) {
		t.Fatalf("refresh tokens sent = %v, want %v", gotRefreshTokens, wantRefreshTokens)
	}

	persisted := readNamedProfileFixture(t, profilePath)
	if persisted.ClaudeAIOauth == nil {
		t.Fatalf("persisted ClaudeAIOauth is nil")
	}

	if persisted.ClaudeAIOauth.AccessToken != "access-rotated-3" {
		t.Errorf(
			"persisted AccessToken = %q, want access-rotated-3",
			persisted.ClaudeAIOauth.AccessToken,
		)
	}

	if persisted.ClaudeAIOauth.RefreshToken != "refresh-rotated-3" {
		t.Errorf(
			"persisted RefreshToken = %q, want refresh-rotated-3",
			persisted.ClaudeAIOauth.RefreshToken,
		)
	}
}

func TestAuthManagerUnsavedRefreshClearedWhenDiskChangesExternally(t *testing.T) {
	currentNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	var (
		mu             sync.Mutex
		seenRefreshTok []string
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedOAuthRefreshRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode refresh request: %v", err)
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		mu.Lock()
		seenRefreshTok = append(seenRefreshTok, req.RefreshToken)
		callNum := len(seenRefreshTok)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if callNum == 1 {
			_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
				AccessToken:  "access-unsaved-1",
				RefreshToken: "refresh-unsaved-1",
				ExpiresIn:    3600,
				Scope:        oauthcredentials.InferenceScope,
			})

			return
		}

		_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
			AccessToken:  "access-from-external-refresh",
			RefreshToken: "refresh-from-external-refresh",
			ExpiresIn:    3600,
			Scope:        oauthcredentials.InferenceScope,
		})
	})
	server := newIPv6TestServer(t, handler)

	initialDoc := oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:  "access-expired",
			RefreshToken: "refresh-original",
			ExpiresAt:    currentNow.Add(-5 * time.Minute).UnixMilli(),
			Scopes:       []string{oauthcredentials.InferenceScope},
		},
		AccountUUID: "acct-external",
	}
	mgr, profilePath, parentDir := newReadOnlyProfileRefreshFixture(
		t,
		server,
		func() time.Time { return currentNow },
		initialDoc,
	)

	tok1, err := mgr.Token(t.Context())
	if err != nil || tok1 != "access-unsaved-1" {
		t.Fatalf("first Token = (%q, %v), want access-unsaved-1", tok1, err)
	}

	if mgr.unsaved == nil {
		t.Fatal("mgr.unsaved = nil, want populated unsaved refresh state")
	}

	// Simulate an external update to the profile file on disk.
	if err := os.Chmod(parentDir, 0o700); err != nil {
		t.Fatalf("chmod writable: %v", err)
	}

	externalDoc := &oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:  "access-external-expired",
			RefreshToken: "refresh-external",
			ExpiresAt:    currentNow.Add(-1 * time.Minute).UnixMilli(),
			Scopes:       []string{oauthcredentials.InferenceScope},
		},
		AccountUUID: "acct-external",
	}
	if err := oauthcredentials.WriteProfileFile(profilePath, externalDoc); err != nil {
		t.Fatalf("external WriteProfileFile: %v", err)
	}

	// ForceRefresh must see the external file change, clear unsaved state, and use refresh-external.
	tok2, err := mgr.ForceRefresh(t.Context())
	if err != nil {
		t.Fatalf("ForceRefresh err = %v", err)
	}

	if tok2 != "access-from-external-refresh" {
		t.Fatalf("ForceRefresh = %q, want access-from-external-refresh", tok2)
	}

	if mgr.unsaved != nil {
		t.Fatalf("mgr.unsaved = %+v, want nil after external disk change and save", mgr.unsaved)
	}

	mu.Lock()
	gotRefreshTokens := slices.Clone(seenRefreshTok)
	mu.Unlock()

	wantRefreshTokens := []string{"refresh-original", "refresh-external"}
	if !slices.Equal(gotRefreshTokens, wantRefreshTokens) {
		t.Fatalf("refresh tokens sent = %v, want %v", gotRefreshTokens, wantRefreshTokens)
	}
}

func TestAuthManagerDefaultProfileNeverRefreshesOrMutatesStore(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	var postCount atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
			AccessToken:  "access-should-never-be-fetched",
			RefreshToken: "refresh-should-never-be-fetched",
			ExpiresIn:    3600,
			Scope:        oauthcredentials.InferenceScope,
		})
	})
	server := newIPv6TestServer(t, handler)

	t.Setenv(OAuthRefreshEndpointEnvVar, server.URL)

	credDir := t.TempDir()
	credPath := filepath.Join(credDir, ".credentials.json")
	originalBytes, err := json.Marshal(oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:  "access-default-expired",
			RefreshToken: "refresh-default",
			ExpiresAt:    fixedNow.Add(-5 * time.Minute).UnixMilli(),
			Scopes:       []string{oauthcredentials.InferenceScope},
		},
	})
	if err != nil {
		t.Fatalf("marshal default credentials: %v", err)
	}

	if err := os.WriteFile(credPath, originalBytes, 0o600); err != nil {
		t.Fatalf("write .credentials.json: %v", err)
	}

	mgr := NewAuthManager(config.AdapterOAuth{}, credDir)
	mgr.platform = "linux"
	mgr.now = func() time.Time { return fixedNow }

	_, tokenErr := mgr.Token(t.Context())
	var credErr *AuthCredentialError
	if !errors.As(tokenErr, &credErr) {
		t.Fatalf("Token err = %v, want *AuthCredentialError", tokenErr)
	}

	_, forceErr := mgr.ForceRefresh(t.Context())
	if !errors.As(forceErr, &credErr) {
		t.Fatalf("ForceRefresh err = %v, want *AuthCredentialError", forceErr)
	}

	if postCount.Load() != 0 {
		t.Fatalf("postCount = %d, want 0 for default profile", postCount.Load())
	}

	afterBytes, err := os.ReadFile(credPath)
	if err != nil {
		t.Fatalf("read .credentials.json: %v", err)
	}

	if !bytes.Equal(afterBytes, originalBytes) {
		t.Fatalf(".credentials.json was mutated for default profile")
	}
}

func TestParseOAuthRefreshResponseDoesNotLeakTokensOnEmptyAccessToken(t *testing.T) {
	previous := &oauthcredentials.Tokens{
		AccessToken:  "access-old",
		RefreshToken: "refresh-old",
		Scopes:       []string{oauthcredentials.InferenceScope},
	}

	rawBody := []byte(`{"refresh_token":"secret-refresh-token-value","expires_in":3600}`)
	_, err := parseOAuthRefreshResponse(http.StatusOK, rawBody, previous, time.Now())
	if err == nil {
		t.Fatal("parseOAuthRefreshResponse err = nil, want *AuthRefreshError")
	}

	var refreshErr *AuthRefreshError
	if !errors.As(err, &refreshErr) {
		t.Fatalf("err = %T (%v), want *AuthRefreshError", err, err)
	}

	if refreshErr.Body != "" {
		t.Errorf("refreshErr.Body = %q, want empty string", refreshErr.Body)
	}

	if strings.Contains(refreshErr.Error(), "secret-refresh-token-value") {
		t.Errorf("refreshErr.Error() leaked raw refresh_token: %q", refreshErr.Error())
	}
}

func TestAuthManagerDeletingProfileFileInvalidatesUnsavedRefresh(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(oauthRefreshResponse{
			AccessToken:  "access-unsaved-deleted",
			RefreshToken: "refresh-unsaved-deleted",
			ExpiresIn:    3600,
			Scope:        oauthcredentials.InferenceScope,
		})
	})
	server := newIPv6TestServer(t, handler)

	initialDoc := oauthcredentials.Document{
		ClaudeAIOauth: &oauthcredentials.Tokens{
			AccessToken:  "access-expired",
			RefreshToken: "refresh-original",
			ExpiresAt:    fixedNow.Add(-5 * time.Minute).UnixMilli(),
			Scopes:       []string{oauthcredentials.InferenceScope},
		},
		AccountUUID: "acct-delete",
	}
	mgr, profilePath, parentDir := newReadOnlyProfileRefreshFixture(
		t,
		server,
		func() time.Time { return fixedNow },
		initialDoc,
	)

	tok, err := mgr.Token(t.Context())
	if err != nil || tok != "access-unsaved-deleted" {
		t.Fatalf("initial Token = (%q, %v), want access-unsaved-deleted", tok, err)
	}

	if mgr.unsaved == nil {
		t.Fatal("mgr.unsaved = nil, want populated unsaved refresh state")
	}

	// Simulate `logout` removing the profile file from disk.
	if err := os.Chmod(parentDir, 0o700); err != nil {
		t.Fatalf("chmod writable: %v", err)
	}

	if err := os.Remove(profilePath); err != nil {
		t.Fatalf("remove profile file: %v", err)
	}

	if _, err := mgr.Token(t.Context()); err == nil {
		t.Fatal("Token after deleting profile file = nil error, want missing credential error")
	}

	if mgr.unsaved != nil {
		t.Fatalf("mgr.unsaved = %+v, want nil after profile file deletion", mgr.unsaved)
	}
}
