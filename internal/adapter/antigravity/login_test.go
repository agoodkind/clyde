package antigravity

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
)

func TestKeepAliveCredentialRefresh(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			source := &testCredentialSource{
				credential: Credential{
					AccessToken:  "before",
					RefreshToken: "renew",
					ExpiresAt:    time.Now().Add(5 * time.Minute),
					Fingerprint:  "before",
					LoginID:      "login",
				},
			}
			refresh := streamTransport(func(*http.Request) (*http.Response, error) {
				return keepAliveResponse(`{"access_token":"after","expires_in":3600}`), nil
			})
			manager := NewAuthManager(
				source,
				AuthManagerOptions{
					HTTPClient: &http.Client{Transport: refresh},
					Endpoint:   "https://localhost/refresh",
					Now:        time.Now,
				},
			)
			dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
				Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
					"antigravity": func(authprofile.ProfileID) (authprofile.TokenSource, error) { return manager, nil },
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			calls := 0
			backend := newPingProvider(
				t,
				func(req *http.Request) (*http.Response, error) {
					calls++
					if calls == 2 && req.Header.Get("Authorization") != "Bearer after" {
						t.Error("ping used an expired token")
					}

					if calls == 3 && req.Header.Get("Authorization") != "Bearer from-file" {
						t.Error("ping ignored the renewed token in the credential source")
					}

					if calls == 1 {
						return keepAliveResponse(cachedFrame + generationFinishedFrame), nil
					}

					return keepAliveResponse(cachedFrame), nil
				},
			)
			backend.auth = dispatcher.ProviderAuth("antigravity")
			if _, err := pingTurn(t.Context(), backend, "chat"); err != nil {
				t.Fatal(err)
			}

			<-time.After(keepAliveInterval)
			synctest.Wait()
			if calls != 2 {
				t.Fatalf("got %d calls after refresh, want foreground and ping", calls)
			}

			manager.mu.Lock()
			source.credential.Fingerprint = "renewed-file"
			source.credential.AccessToken = "from-file"
			source.credential.ExpiresAt = time.Now().Add(time.Hour)
			manager.mu.Unlock()
			<-time.After(keepAliveInterval)
			synctest.Wait()
			if calls != 3 {
				t.Fatalf(
					"got %d calls after updating the credential file, want one more ping",
					calls,
				)
			}

			manager.mu.Lock()
			source.credential.Fingerprint = "different-login"
			source.credential.LoginID = "different-login"
			source.credential.RefreshToken = "different-refresh"
			source.credential.AccessToken = "different"
			source.credential.ExpiresAt = time.Now().Add(time.Hour)
			manager.mu.Unlock()
			<-time.After(keepAliveInterval)
			synctest.Wait()
			if calls != 3 {
				t.Fatal("ping continued with another login")
			}
		},
	)
}

func TestKeepAliveRouteChangeByProfile(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
				Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
					"antigravity": func(id authprofile.ProfileID) (authprofile.TokenSource, error) {
						return staticBaselineTokenAuth(id), nil
					},
				},
				PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
					11436: {"antigravity": {"primary", "one"}},
					11437: {"antigravity": {"two"}},
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			calls := 0
			backend := newPingProvider(
				t,
				func(req *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 && req.Header.Get("Authorization") != "Bearer one" {
						t.Error("turn did not use the fallback profile")
					}

					if calls > 2 && req.Header.Get("Authorization") != "Bearer two" {
						t.Error("wrong account sent a ping")
					}

					if calls <= 2 {
						return keepAliveResponse(promptReadFrame + generationFinishedFrame), nil
					}

					return keepAliveResponse(promptReadFrame), nil
				},
			)
			backend.auth = dispatcher.ProviderAuth("antigravity")
			original := backend.client.httpClient.Transport
			backend.client.httpClient.Transport = streamTransport(
				func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == availableModelsPath {
						return keepAliveResponse(
							`{"models":{"model":{"modelExperiments":{"experiments":{"claude-keepalive-stop-on-close":{"boolValue":true}}}}}}`,
						), nil
					}

					return original.RoundTrip(req)
				},
			)
			registry := provider.NewRegistry[provider.Dispatch]()
			registry.Register(backend)

			for _, port := range []int{11436, 11437} {
				ctx := authprofile.WithIngressPort(context.Background(), port)
				if port == 11436 {
					ctx = authprofile.WithProfileOverride(ctx, "antigravity", "one")
				}

				if _, err := pingTurn(ctx, backend, "chat"); err != nil {
					t.Fatal(err)
				}
			}

			registry.ReleaseOtherRoutes(
				authprofile.WithIngressPort(t.Context(), 11436),
				resolver.ProviderCodex,
				"chat",
			)
			<-time.After(keepAliveInterval)
			synctest.Wait()
			if calls != 3 {
				t.Fatalf("got %d calls, want one ping from the second listener", calls)
			}
		},
	)
}

type testKeepAliveAuth func(context.Context) (string, string, error)

func (auth testKeepAliveAuth) AccountToken(ctx context.Context) (string, string, error) {
	return auth(ctx)
}

func (auth testKeepAliveAuth) Token(ctx context.Context) (string, error) {
	token, _, err := auth(ctx)

	return token, err
}

func TestKeepAliveDelayedTurnCannotReplaceNewAccount(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			oldLookup := make(chan struct{})
			oldTurn := make(chan error, 1)
			sent := make(chan string, 8)
			var lookups atomic.Int32
			backend := newPingProvider(
				t,
				func(req *http.Request) (*http.Response, error) {
					sent <- req.Header.Get("Authorization")

					if len(sent) <= 3 {
						return keepAliveResponse(promptReadFrame + generationFinishedFrame), nil
					}

					return keepAliveResponse(promptReadFrame), nil
				},
			)
			backend.auth = testKeepAliveAuth(func(context.Context) (string, string, error) {
				switch lookups.Add(1) {
				case 1:
					return "old", "old-account", nil
				case 2:
					<-oldLookup

					return "old", "old-account", nil
				default:
					return "new", "new-account", nil
				}
			})

			if _, err := pingTurn(t.Context(), backend, "other-chat"); err != nil {
				t.Fatal(err)
			}

			go func() {
				_, err := pingTurn(t.Context(), backend, "chat")
				oldTurn <- err
			}()
			synctest.Wait()
			if _, err := pingTurn(t.Context(), backend, "chat"); err != nil {
				t.Fatal(err)
			}

			close(oldLookup)
			if err := <-oldTurn; err != nil {
				t.Fatal(err)
			}

			<-time.After(keepAliveInterval)
			synctest.Wait()
			if len(sent) != 4 {
				t.Fatalf(
					"got %d requests, want three turns and a ping under the new account",
					len(sent),
				)
			}

			for range 3 {
				<-sent
			}

			if <-sent != "Bearer new" {
				t.Fatal("the ping did not use the new account")
			}
		},
	)
}
