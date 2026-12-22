package oauthlogin_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/providers/antigravity/oauthcredentials"
	"goodkind.io/clyde/internal/providers/antigravity/oauthlogin"
)

func newLoopbackServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}

	server := httptest.NewUnstartedServer(handler)
	if server.Listener != nil {
		_ = server.Listener.Close()
	}

	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return server
}

func TestRunLoopbackBrowserFlowExchangesPKCEAndPopulatesDocument(t *testing.T) {
	fixedNow := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	var observedChallenge string
	var observedRedirect string

	oauthServer := newLoopbackServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				if err := r.ParseForm(); err != nil {
					t.Fatalf("parse token form: %v", err)
				}

				if r.Form.Get("client_id") != "fixture-client" ||
					r.Form.Get("client_secret") != "fixture-secret" ||
					r.Form.Get("code") != "fixture-auth-code" ||
					r.Form.Get("redirect_uri") != observedRedirect {
					t.Fatalf("unexpected token exchange form: %v", r.Form)
				}

				verifier := r.Form.Get("code_verifier")
				digest := sha256.Sum256([]byte(verifier))
				if base64.RawURLEncoding.EncodeToString(digest[:]) != observedChallenge {
					t.Fatal("PKCE verifier did not match authorization challenge")
				}

				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(
					[]byte(
						`{"access_token":"fresh-access","refresh_token":"fresh-refresh","token_type":"Bearer","expires_in":3600,"id_token":"fixture-id"}`,
					),
				)
			case "/userinfo":
				if r.Header.Get("Authorization") != "Bearer fresh-access" {
					t.Fatalf("unexpected userinfo auth header: %q", r.Header.Get("Authorization"))
				}

				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"email":"person@example.com"}`))
			default:
				t.Fatalf("unexpected OAuth test server path %q", r.URL.Path)
			}
		}),
	)

	var out bytes.Buffer
	result, err := oauthlogin.Run(
		t.Context(),
		oauthlogin.LoginOptions{
			ClientID:         "fixture-client",
			ClientSecret:     "fixture-secret",
			CallbackPort:     0,
			AuthEndpoint:     "https://accounts.google.com/o/oauth2/v2/auth",
			TokenEndpoint:    oauthServer.URL + "/token",
			UserInfoEndpoint: oauthServer.URL + "/userinfo",
			HTTPClient:       oauthServer.Client(),
			Out:              &out,
			Now:              func() time.Time { return fixedNow },
			ResolveProject: func(_ context.Context, accessToken string) (string, error) {
				if accessToken != "fresh-access" {
					t.Fatalf("ResolveProject access token = %q, want fresh-access", accessToken)
				}

				return "fixture-project", nil
			},
			OpenBrowser: func(ctx context.Context, rawAuthURL string) error {
				parsed, parseErr := url.Parse(rawAuthURL)
				if parseErr != nil {
					return parseErr
				}

				query := parsed.Query()
				if query.Get("access_type") != "offline" ||
					query.Get("prompt") != "consent" ||
					query.Get("code_challenge_method") != "S256" {
					t.Fatalf("unexpected authorization query: %v", query)
				}

				observedChallenge = query.Get("code_challenge")
				observedRedirect = query.Get("redirect_uri")
				cbURL, cbErr := url.Parse(observedRedirect)
				if cbErr != nil {
					return cbErr
				}

				cbQuery := cbURL.Query()
				cbQuery.Set("code", "fixture-auth-code")
				cbQuery.Set("state", query.Get("state"))
				cbURL.RawQuery = cbQuery.Encode()

				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, cbURL.String(), nil)
				if reqErr != nil {
					return reqErr
				}

				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					return doErr
				}

				_ = resp.Body.Close()

				return nil
			},
		},
	)
	if err != nil {
		t.Fatalf("oauthlogin.Run: %v", err)
	}

	doc := result.Document
	if doc.Token == nil || doc.Token.AccessToken != "fresh-access" ||
		doc.Token.RefreshToken != "fresh-refresh" ||
		!doc.Token.Expiry.Equal(fixedNow.Add(time.Hour)) {
		t.Fatalf("unexpected token: %+v", doc.Token)
	}

	if doc.Email != "person@example.com" || doc.ProjectID != "fixture-project" ||
		doc.ClientIDSHA256 != oauthcredentials.ClientIDDigest("fixture-client") {
		t.Fatalf("unexpected document metadata: %+v", doc)
	}
}

func TestRunLoopbackRejectsStateMismatch(t *testing.T) {
	var out bytes.Buffer
	_, err := oauthlogin.Run(
		t.Context(),
		oauthlogin.LoginOptions{
			ClientID:     "fixture-client",
			ClientSecret: "fixture-secret",
			CallbackPort: 0,
			Out:          &out,
			OpenBrowser: func(ctx context.Context, rawAuthURL string) error {
				parsed, parseErr := url.Parse(rawAuthURL)
				if parseErr != nil {
					return parseErr
				}

				cbURL, cbErr := url.Parse(parsed.Query().Get("redirect_uri"))
				if cbErr != nil {
					return cbErr
				}

				cbQuery := cbURL.Query()
				cbQuery.Set("code", "fixture-auth-code")
				cbQuery.Set("state", "wrong-state")
				cbURL.RawQuery = cbQuery.Encode()

				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, cbURL.String(), nil)
				if reqErr != nil {
					return reqErr
				}

				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					return doErr
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusBadRequest {
					t.Fatalf("callback status = %d, want 400", resp.StatusCode)
				}

				return nil
			},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "state did not match") {
		t.Fatalf("error = %v, want state mismatch error", err)
	}
}

func TestParseManualCallbackInput(t *testing.T) {
	code, err := oauthlogin.ParseManualCallbackInput(
		"http://localhost:51121/oauth-callback?code=abc123&state=expected-state\n",
		"expected-state",
	)
	if err != nil || code != "abc123" {
		t.Fatalf("redirect URL parse = (%q, %v), want (abc123, nil)", code, err)
	}

	rawCode, err := oauthlogin.ParseManualCallbackInput("raw-code-456\n", "expected-state")
	if err != nil || rawCode != "raw-code-456" {
		t.Fatalf("raw code parse = (%q, %v), want (raw-code-456, nil)", rawCode, err)
	}

	if _, err := oauthlogin.ParseManualCallbackInput(
		"http://localhost:51121/oauth-callback?code=abc123&state=bad-state",
		"expected-state",
	); err == nil {
		t.Fatal("expected state mismatch error for pasted redirect URL")
	}
}
