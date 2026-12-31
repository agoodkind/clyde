package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func submitConsent(t *testing.T, ctx context.Context, link string) string {
	t.Helper()
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}

	query := parsed.Query()
	redirect := query.Get("redirect_uri")
	visitCallback(t, ctx, redirect, query.Get("state"), "Return to the terminal to finish")

	return redirect
}

func visitCallback(t *testing.T, ctx context.Context, redirect, state, want string) {
	t.Helper()
	endpoint := redirect + "?code=fixture-code&state=" + url.QueryEscape(state)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), want) || strings.Contains(string(body), "fixture-code") {
		t.Fatalf("callback response %d %q: %v", resp.StatusCode, body, err)
	}
}

func TestAntigravityVerificationBrowserRetry(t *testing.T) {
	var redirect string
	var links []string
	open := func(ctx context.Context, link string) error {
		if redirect == "" {
			redirect = submitConsent(t, ctx, link)
		} else {
			links = append(links, link)
			visitCallback(t, ctx, redirect, "unrelated", "Return to the terminal to check")
		}

		return nil
	}
	var checks atomic.Int32
	result, prompts, err := verificationLogin(
		t,
		t.Context(),
		t.TempDir(),
		"\n\n",
		open,
		func(w http.ResponseWriter, _ *http.Request) {
			switch checks.Add(1) {
			case 1:
				_, _ = io.WriteString(w, pendingTier)
			case 2:
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(
					w,
					`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"`+freshLink+`"}}]}}`,
				)
			default:
				_, _ = io.WriteString(w, activeProject)
			}
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if result.Profile != "work" || result.ProjectID != "verified" ||
		!slices.Equal(links, []string{firstLink, freshLink}) ||
		strings.Count(prompts, "press Enter to retry") != 2 {
		t.Fatalf(
			"unexpected profile %s, project %s or verification attempts %d",
			result.Profile,
			result.ProjectID,
			len(links),
		)
	}
}

func TestAntigravityCancelAtVerification(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var redirect string
	open := func(ctx context.Context, link string) error {
		if link == firstLink {
			cancel()

			return nil
		}

		redirect = submitConsent(t, ctx, link)

		return nil
	}
	_, prompts, err := verificationLogin(
		t,
		ctx,
		t.TempDir(),
		"\n",
		open,
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, pendingTier)
		},
	)
	if !errors.Is(err, context.Canceled) || !strings.Contains(prompts, firstLink) {
		t.Fatalf("expected cancellation during verification, got %v", err)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, redirect, nil)
	if err != nil {
		t.Fatal(err)
	}

	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("callback listener still accepted requests after cancellation")
	}
}
