package oauthlogin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

type verificationChallenge interface {
	error
	VerificationURL() string
}

func (options LoginOptions) resolveVerifiedProject(
	ctx context.Context,
	accessToken string,
) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			slog.WarnContext(
				ctx,
				"antigravity.oauth_login.verification_canceled",
				"concern",
				"adapter.providers.antigravity.oauth",
			)

			return "", fmt.Errorf("check Antigravity account: %w", err)
		}

		project, err := options.ResolveProject(ctx, accessToken)
		challenge, required := errors.AsType[verificationChallenge](err)
		if !required {
			return project, err
		}

		if err := options.promptVerification(ctx, challenge.VerificationURL()); err != nil {
			return "", err
		}
	}
}

func (options LoginOptions) promptVerification(ctx context.Context, link string) error {
	if _, err := fmt.Fprintf(
		options.Out,
		"Google requires account verification for this Antigravity account.\n%s\n"+
			"Complete verification in the browser, then press Enter to retry.\n"+
			"If the link expires, press Enter to request a new one.\n",
		link,
	); err != nil {
		slog.ErrorContext(
			ctx,
			"antigravity.oauth_login.verification_prompt_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"err",
			err,
		)

		return fmt.Errorf("display Antigravity verification instructions: %w", err)
	}

	if !options.NoBrowser {
		options.launchBrowser(ctx, link)
	}

	if _, err := readLineWithContext(ctx, options.In); err != nil {
		return fmt.Errorf("wait for Antigravity account verification: %w", err)
	}

	return nil
}

func (options LoginOptions) launchBrowser(ctx context.Context, link string) {
	if err := options.OpenBrowser(ctx, link); err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.browser_launch_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)
	}
}
