package oauthlogin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"goodkind.io/clyde/internal/providers/antigravity/oauthcredentials"
)

var (
	errMissingClientCredentials = errors.New("oauth client ID and client secret are required")
	errInvalidCallbackPort      = errors.New("callback port must be between 0 and 65535")
	errNoBrowserEphemeralPort   = errors.New(
		"manual --no-browser mode requires a non-zero --callback-port or configured redirect_uri",
	)
	errUnsupportedBrowserPlatform = errors.New("automatic browser launch is unsupported on this OS")
)

// LoginOptions configures one interactive or manual Antigravity OAuth login.
type LoginOptions struct {
	ClientID              string
	ClientSecret          string
	ConfiguredRedirectURI string
	CallbackPort          int
	NoBrowser             bool
	Scopes                []string
	AuthEndpoint          string
	TokenEndpoint         string
	UserInfoEndpoint      string
	CallbackTimeout       time.Duration
	HTTPClient            *http.Client
	In                    io.Reader
	Out                   io.Writer
	OpenBrowser           func(ctx context.Context, authURL string) error
	ResolveProject        func(ctx context.Context, accessToken string) (string, error)
	Now                   func() time.Time
}

// LoginResult holds the completed Antigravity OAuth login document and URI.
type LoginResult struct {
	Document    oauthcredentials.Document
	RedirectURI string
}

// Run executes the Google OAuth consent flow and returns a token document.
//
// In browser mode, Run binds a local loopback callback listener, opens the
// default browser, exchanges the authorization code, fetches the account
// email, and runs optional Code Assist project onboarding.
//
// Results:
//   - login result: populated credential document and final redirect URI.
//   - error: invalid options, consent denial, state mismatch, or HTTP error.
func Run(ctx context.Context, options LoginOptions) (LoginResult, error) {
	resolved, err := normalizeLoginOptions(options)
	if err != nil {
		return LoginResult{}, err
	}

	state, err := GenerateState()
	if err != nil {
		return LoginResult{}, err
	}

	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		return LoginResult{}, err
	}

	code, redirectURI, err := obtainAuthorizationCode(ctx, resolved, state, challenge)
	if err != nil {
		return LoginResult{}, err
	}

	token, idToken, err := exchangeAuthorizationCode(
		ctx,
		resolved.HTTPClient,
		resolved.TokenEndpoint,
		resolved.ClientID,
		resolved.ClientSecret,
		redirectURI,
		code,
		verifier,
		resolved.Now,
	)
	if err != nil {
		return LoginResult{}, err
	}

	email, err := fetchUserEmail(
		ctx,
		resolved.HTTPClient,
		resolved.UserInfoEndpoint,
		token.AccessToken,
	)
	if err != nil {
		return LoginResult{}, err
	}

	projectID := ""
	if resolved.ResolveProject != nil {
		projectID, err = resolved.ResolveProject(ctx, token.AccessToken)
		if err != nil {
			return LoginResult{}, err
		}
	}

	document := oauthcredentials.Document{
		Token:          token,
		AuthMethod:     "oauth",
		IDToken:        idToken,
		ClientIDSHA256: oauthcredentials.ClientIDDigest(resolved.ClientID),
		Email:          email,
		ProjectID:      projectID,
	}

	return LoginResult{
		Document:    document,
		RedirectURI: redirectURI,
	}, nil
}

func normalizeLoginOptions(options LoginOptions) (LoginOptions, error) {
	options.ClientID = strings.TrimSpace(options.ClientID)
	options.ClientSecret = strings.TrimSpace(options.ClientSecret)
	if options.ClientID == "" || options.ClientSecret == "" {
		return LoginOptions{}, errMissingClientCredentials
	}

	if options.CallbackPort < 0 || options.CallbackPort > 65535 {
		return LoginOptions{}, errInvalidCallbackPort
	}

	if len(options.Scopes) == 0 {
		options.Scopes = oauthcredentials.Scopes()
	}

	if strings.TrimSpace(options.AuthEndpoint) == "" {
		options.AuthEndpoint = DefaultAuthEndpoint
	}

	if strings.TrimSpace(options.TokenEndpoint) == "" {
		options.TokenEndpoint = DefaultTokenEndpoint
	}

	if strings.TrimSpace(options.UserInfoEndpoint) == "" {
		options.UserInfoEndpoint = DefaultUserInfoEndpoint
	}

	if options.CallbackTimeout <= 0 {
		options.CallbackTimeout = DefaultCallbackTimeout
	}

	if options.HTTPClient == nil {
		options.HTTPClient = http.DefaultClient
	}

	if options.Out == nil {
		options.Out = io.Discard
	}

	if options.OpenBrowser == nil {
		options.OpenBrowser = openSystemBrowser
	}

	if options.Now == nil {
		options.Now = time.Now
	}

	return options, nil
}

func obtainAuthorizationCode(
	ctx context.Context,
	options LoginOptions,
	state string,
	challenge string,
) (string, string, error) {
	if options.NoBrowser {
		return obtainManualCode(ctx, options, state, challenge)
	}

	return obtainLoopbackCode(ctx, options, state, challenge)
}

func obtainLoopbackCode(
	ctx context.Context,
	options LoginOptions,
	state string,
	challenge string,
) (string, string, error) {
	callback, err := startCallbackServer(
		ctx,
		options.ConfiguredRedirectURI,
		options.CallbackPort,
		state,
	)
	if err != nil {
		return "", "", err
	}
	defer callback.close(ctx)

	authURL, err := BuildAuthorizationURL(
		options.AuthEndpoint,
		options.ClientID,
		callback.redirectURI,
		state,
		challenge,
		options.Scopes,
	)
	if err != nil {
		return "", "", err
	}

	_, _ = fmt.Fprintf(
		options.Out,
		"Open this URL in a browser if it does not open automatically:\n%s\n",
		authURL,
	)
	if err := options.OpenBrowser(ctx, authURL); err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.browser_launch_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)
	}

	waitCtx, cancel := context.WithTimeout(ctx, options.CallbackTimeout)
	defer cancel()
	code, err := callback.wait(waitCtx)
	if err != nil {
		return "", "", err
	}

	return code, callback.redirectURI, nil
}

func obtainManualCode(
	ctx context.Context,
	options LoginOptions,
	state string,
	challenge string,
) (string, string, error) {
	redirectURI, err := resolveManualRedirectURI(
		options.ConfiguredRedirectURI,
		options.CallbackPort,
	)
	if err != nil {
		return "", "", err
	}

	authURL, err := BuildAuthorizationURL(
		options.AuthEndpoint,
		options.ClientID,
		redirectURI,
		state,
		challenge,
		options.Scopes,
	)
	if err != nil {
		return "", "", err
	}

	_, _ = fmt.Fprintf(
		options.Out,
		"Open this URL in a browser and paste the final redirect URL or code:\n%s\n> ",
		authURL,
	)

	line, err := readLineWithContext(ctx, options.In)
	if err != nil {
		return "", "", err
	}

	code, err := ParseManualCallbackInput(line, state)
	if err != nil {
		return "", "", err
	}

	return code, redirectURI, nil
}

func resolveManualRedirectURI(configuredRedirectURI string, port int) (string, error) {
	trimmed := strings.TrimSpace(configuredRedirectURI)
	if trimmed != "" {
		return trimmed, nil
	}

	if port == 0 {
		return "", errNoBrowserEphemeralPort
	}

	return buildCallbackURL(schemeHTTP, "localhost", port, DefaultCallbackPath), nil
}

type lineReadResult struct {
	line string
	err  error
}

func readLineWithContext(ctx context.Context, reader io.Reader) (string, error) {
	if reader == nil {
		return "", errMissingAuthCode
	}

	results := make(chan lineReadResult, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error(
					"antigravity.oauth_login.stdin_panic",
					"concern",
					"adapter.providers.antigravity.oauth",
					"err",
					fmt.Errorf("%w: %v", errCallbackGoroutinePanic, recovered),
				)
			}
		}()

		buffered := bufio.NewReader(reader)
		text, err := buffered.ReadString('\n')
		if errors.Is(err, io.EOF) && strings.TrimSpace(text) != "" {
			err = nil
		}

		results <- lineReadResult{line: text, err: err}
	}()

	select {
	case <-ctx.Done():
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.stdin_canceled",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("read manual OAuth callback input: %w", ctx.Err())
	case res := <-results:
		if res.err != nil {
			slog.WarnContext(
				ctx,
				"antigravity.oauth_login.stdin_read_failed",
				"concern",
				"adapter.providers.antigravity.oauth",
			)

			return "", fmt.Errorf("read manual OAuth callback input: %w", res.err)
		}

		return res.line, nil
	}
}

type browserPlatform string

const (
	browserPlatformDarwin browserPlatform = "darwin"
	browserPlatformLinux  browserPlatform = "linux"
)

func openSystemBrowser(ctx context.Context, authURL string) error {
	var commandName string
	switch browserPlatform(runtime.GOOS) {
	case browserPlatformDarwin:
		commandName = "open"
	case browserPlatformLinux:
		commandName = "xdg-open"
	default:
		return errUnsupportedBrowserPlatform
	}

	slog.InfoContext(
		ctx,
		"antigravity.oauth_login.browser_launch",
		"concern",
		"adapter.providers.antigravity.oauth",
	)
	cmd := exec.CommandContext(ctx, commandName, authURL)
	if err := cmd.Run(); err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.browser_exec_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return fmt.Errorf("launch browser: %w", err)
	}

	return nil
}
