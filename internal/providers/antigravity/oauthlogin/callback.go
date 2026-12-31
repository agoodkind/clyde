package oauthlogin

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultCallbackPort is the loopback port used for OAuth callbacks.
	DefaultCallbackPort = 51121
	// DefaultCallbackPath is the HTTP path for OAuth callback requests.
	DefaultCallbackPath = "/oauth-callback"
	// DefaultCallbackTimeout bounds how long login waits for consent.
	DefaultCallbackTimeout = 5 * time.Minute

	maxDualStackBindAttempts = 10
	callbackReadHeaderBudget = 10 * time.Second
	callbackShutdownBudget   = 2 * time.Second
	schemeHTTP               = "http"
	schemeHTTPS              = "https"
)

var (
	errInvalidRedirectURI     = errors.New("redirect_uri must be an http or https URL")
	errNonLoopbackRedirectURI = errors.New(
		"redirect_uri must target localhost or loopback for browser mode",
	)
	errStateMismatch           = errors.New("oauth callback state did not match")
	errMissingAuthCode         = errors.New("oauth callback did not include an authorization code")
	errOAuthCallbackDenied     = errors.New("oauth provider rejected authorization")
	errNoLoopbackAddresses     = errors.New("no loopback addresses resolved for callback host")
	errCallbackPortUnavailable = errors.New("unable to bind OAuth callback listener")
	errCallbackGoroutinePanic  = errors.New("panic in OAuth callback goroutine")
)

type callbackResult struct {
	code string
	err  error
}

type callbackServer struct {
	redirectURI string
	server      *http.Server
	listeners   []net.Listener
	results     chan callbackResult
}

func startCallbackServer(
	ctx context.Context,
	configuredRedirectURI string,
	port int,
	expectedState string,
) (*callbackServer, error) {
	host, callbackPort, callbackPath, scheme, err := resolveCallbackTarget(
		configuredRedirectURI,
		port,
	)
	if err != nil {
		return nil, err
	}

	listeners, boundPort, err := bindLoopbackListeners(ctx, host, callbackPort)
	if err != nil {
		return nil, err
	}

	redirectURI := buildCallbackURL(scheme, host, boundPort, callbackPath)
	results := make(chan callbackResult, 1)
	var once sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc(
		callbackPath,
		func(writer http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodGet {
				http.Error(writer, "Method not allowed.", http.StatusMethodNotAllowed)

				return
			}

			first := false
			once.Do(func() {
				first = true
				results <- handleOAuthCallback(writer, request, expectedState)
			})
			if !first {
				writeCallbackHTML(
					writer,
					http.StatusOK,
					"Return to the terminal to check the Antigravity login.",
				)
			}
		},
	)

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: callbackReadHeaderBudget,
	}

	for _, listener := range listeners {
		go func(active net.Listener) {
			defer func() {
				if recovered := recover(); recovered != nil {
					slog.Error(
						"antigravity.oauth_login.callback_panic",
						"concern",
						"adapter.providers.antigravity.oauth",
						"err",
						fmt.Errorf("%w: %v", errCallbackGoroutinePanic, recovered),
					)
				}
			}()
			_ = server.Serve(active)
		}(
			listener,
		)
	}

	return &callbackServer{
		redirectURI: redirectURI,
		server:      server,
		listeners:   listeners,
		results:     results,
	}, nil
}

func (cb *callbackServer) wait(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.callback_canceled",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("wait for OAuth callback: %w", ctx.Err())
	case res := <-cb.results:
		return res.code, res.err
	}
}

func (cb *callbackServer) close(ctx context.Context) {
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callbackShutdownBudget)
	defer cancel()

	_ = cb.server.Shutdown(shutdownCtx)
	for _, listener := range cb.listeners {
		_ = listener.Close()
	}
}

func handleOAuthCallback(
	writer http.ResponseWriter,
	request *http.Request,
	expectedState string,
) callbackResult {
	query := request.URL.Query()
	if oauthErr := strings.TrimSpace(query.Get("error")); oauthErr != "" {
		writeCallbackHTML(
			writer,
			http.StatusBadRequest,
			"Antigravity authentication failed. You can close this tab.",
		)

		return callbackResult{
			code: "",
			err:  fmt.Errorf("%w: %s", errOAuthCallbackDenied, oauthErr),
		}
	}

	if !statesMatch(query.Get("state"), expectedState) {
		writeCallbackHTML(
			writer,
			http.StatusBadRequest,
			"Antigravity authentication state mismatch. You can close this tab.",
		)

		return callbackResult{
			code: "",
			err:  errStateMismatch,
		}
	}

	code := strings.TrimSpace(query.Get("code"))
	if code == "" {
		writeCallbackHTML(
			writer,
			http.StatusBadRequest,
			"Antigravity authentication did not include a code. You can close this tab.",
		)

		return callbackResult{
			code: "",
			err:  errMissingAuthCode,
		}
	}

	writeCallbackHTML(
		writer,
		http.StatusOK,
		"Clyde received Google’s response. Return to the terminal to finish signing in to Antigravity.",
	)

	return callbackResult{code: code, err: nil}
}

func writeCallbackHTML(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(statusCode)
	_, _ = fmt.Fprintf(w, "<!doctype html><html><body><p>%s</p></body></html>\n", message)
}

func resolveCallbackTarget(
	configuredRedirectURI string,
	port int,
) (string, int, string, string, error) {
	trimmed := strings.TrimSpace(configuredRedirectURI)
	if trimmed == "" {
		return "localhost", port, DefaultCallbackPath, schemeHTTP, nil
	}

	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != schemeHTTP && parsed.Scheme != schemeHTTPS) ||
		parsed.Host == "" {
		return "", 0, "", "", errInvalidRedirectURI
	}

	host := parsed.Hostname()
	if !isLoopbackHost(host) {
		return "", 0, "", "", errNonLoopbackRedirectURI
	}

	parsedPort := 0
	if rawPort := parsed.Port(); rawPort != "" {
		parsedPort, err = strconv.Atoi(rawPort)
		if err != nil || parsedPort < 0 || parsedPort > 65535 {
			return "", 0, "", "", errInvalidRedirectURI
		}
	}

	path := parsed.Path
	if path == "" {
		path = DefaultCallbackPath
	}

	return host, parsedPort, path, parsed.Scheme, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

func buildCallbackURL(scheme, host string, port int, path string) string {
	hostPort := net.JoinHostPort(host, strconv.Itoa(port))

	return (&url.URL{
		Scheme: scheme,
		Host:   hostPort,
		Path:   path,
	}).String()
}

func bindLoopbackListeners(
	ctx context.Context,
	host string,
	requestedPort int,
) ([]net.Listener, int, error) {
	addrs, err := resolveLoopbackIPs(ctx, host)
	if err != nil {
		return nil, 0, err
	}

	attempts := 1
	if requestedPort == 0 {
		attempts = maxDualStackBindAttempts
	}

	var lastErr error

	for range attempts {
		listeners, port, bindErr := tryBindLoopbackSet(ctx, addrs, requestedPort)
		if bindErr == nil {
			return listeners, port, nil
		}

		lastErr = bindErr
	}

	slog.WarnContext(
		ctx,
		"antigravity.oauth_login.callback_bind_failed",
		"concern",
		"adapter.providers.antigravity.oauth",
	)

	return nil, 0, fmt.Errorf("%w: %w", errCallbackPortUnavailable, lastErr)
}

func resolveLoopbackIPs(ctx context.Context, host string) ([]string, error) {
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return []string{ip.String()}, nil
	}

	resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.callback_lookup_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return nil, fmt.Errorf("resolve callback host: %w", err)
	}

	seen := make(map[string]bool)
	var ips []string

	for _, entry := range resolved {
		if !entry.IP.IsLoopback() {
			continue
		}

		text := entry.IP.String()
		if seen[text] {
			continue
		}

		seen[text] = true
		ips = append(ips, text)
	}

	if len(ips) == 0 {
		return nil, errNoLoopbackAddresses
	}

	return ips, nil
}

func tryBindLoopbackSet(
	ctx context.Context,
	ips []string,
	requestedPort int,
) ([]net.Listener, int, error) {
	var listenConfig net.ListenConfig
	var listeners []net.Listener
	closeAll := func() {
		for _, listener := range listeners {
			_ = listener.Close()
		}
	}

	boundPort := requestedPort

	for _, ip := range ips {
		addr := net.JoinHostPort(ip, strconv.Itoa(boundPort))
		listener, err := listenConfig.Listen(ctx, "tcp", addr)
		if err != nil {
			closeAll()
			slog.WarnContext(
				ctx,
				"antigravity.oauth_login.callback_bind_attempt_failed",
				"concern",
				"adapter.providers.antigravity.oauth",
			)

			return nil, 0, fmt.Errorf("bind callback address: %w", err)
		}

		listeners = append(listeners, listener)
		if boundPort == 0 {
			tcpAddr, ok := listener.Addr().(*net.TCPAddr)
			if !ok {
				closeAll()

				return nil, 0, errCallbackPortUnavailable
			}

			boundPort = tcpAddr.Port
		}
	}

	return listeners, boundPort, nil
}

// ParseManualCallbackInput extracts an authorization code from pasted input.
//
// When the input is a redirect URL, the parser verifies the OAuth state
// parameter against the expected state before returning the code.
//
// Results:
//   - authorization code: trimmed code ready for token exchange.
//   - error: blank input, provider error parameter, or state mismatch.
func ParseManualCallbackInput(rawInput string, expectedState string) (string, error) {
	trimmed := strings.TrimSpace(rawInput)
	if trimmed == "" {
		return "", errMissingAuthCode
	}

	if strings.HasPrefix(trimmed, schemeHTTP+"://") ||
		strings.HasPrefix(trimmed, schemeHTTPS+"://") {
		parsed, err := url.Parse(trimmed)
		if err != nil {
			slog.Warn(
				"antigravity.oauth_login.manual_url_parse_failed",
				"concern",
				"adapter.providers.antigravity.oauth",
			)

			return "", fmt.Errorf("parse pasted redirect URL: %w", err)
		}

		query := parsed.Query()
		if oauthErr := strings.TrimSpace(query.Get("error")); oauthErr != "" {
			slog.Warn(
				"antigravity.oauth_login.manual_provider_error",
				"concern",
				"adapter.providers.antigravity.oauth",
			)

			return "", fmt.Errorf("%w: %s", errOAuthCallbackDenied, oauthErr)
		}

		if !statesMatch(query.Get("state"), expectedState) {
			return "", errStateMismatch
		}

		code := strings.TrimSpace(query.Get("code"))
		if code == "" {
			return "", errMissingAuthCode
		}

		return code, nil
	}

	return trimmed, nil
}

func statesMatch(got string, expected string) bool {
	if expected == "" || len(got) != len(expected) {
		return false
	}

	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}
