package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/cli/output"
	"goodkind.io/clyde/internal/response"
)

const (
	subcmdStatus        = "status"
	subcmdLogout        = "logout"
	subcmdList          = "list"
	statusAuthenticated = "authenticated"

	maxCredentialImportBytes = 1 << 20
)

var (
	errImportSourceRequired    = errors.New("specify --from-file <path> or --stdin")
	errImportSourceConflict    = errors.New("pass either --from-file or --stdin, not both")
	errDefaultProfileImmutable = errors.New(
		"default profile is provider-owned; pass a named --profile",
	)
	errPayloadTooLarge = errors.New("credential payload exceeds maximum size of 1 MiB")
	errEmptyPayload    = errors.New("credential payload is empty")
)

type providerImportSummary struct {
	Profile         string     `json:"profile"`
	Status          string     `json:"status"`
	Source          string     `json:"source"`
	Path            string     `json:"path"`
	AccountID       string     `json:"account_id,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	HasRefreshToken bool       `json:"has_refresh_token"`
}

type providerStatusSummary struct {
	Profile         string     `json:"profile"`
	Authenticated   bool       `json:"authenticated"`
	Source          string     `json:"source,omitempty"`
	Path            string     `json:"path,omitempty"`
	AccountID       string     `json:"account_id,omitempty"`
	AuthMode        string     `json:"auth_mode,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	HasRefreshToken bool       `json:"has_refresh_token"`
}

type providerProfileEntry struct {
	Profile         string     `json:"profile"`
	Path            string     `json:"path"`
	AccountID       string     `json:"account_id,omitempty"`
	AuthMode        string     `json:"auth_mode,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	HasRefreshToken bool       `json:"has_refresh_token"`
}

type providerListSummary struct {
	Profiles []providerProfileEntry `json:"profiles"`
}

func requireNamedProfile(rawProfile string, providerLabel string) (authprofile.ProfileID, error) {
	parsed, err := authprofile.ParseProfileID(strings.TrimSpace(rawProfile))
	if err != nil {
		slog.Warn(
			"cli.auth.invalid_profile",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
			"provider",
			providerLabel,
			"err",
			err,
		)

		return "", fmt.Errorf("invalid %s profile: %w", providerLabel, err)
	}

	if parsed == authprofile.DefaultProfile {
		return "", fmt.Errorf("%s: %w", providerLabel, errDefaultProfileImmutable)
	}

	return parsed, nil
}

func readCredentialImportBytes(
	factory *cli.Factory,
	fromFile string,
	useStdin bool,
) ([]byte, error) {
	trimmedFile := strings.TrimSpace(fromFile)
	if trimmedFile == "" && !useStdin {
		return nil, errImportSourceRequired
	}

	if trimmedFile != "" && useStdin {
		return nil, errImportSourceConflict
	}

	var raw []byte
	var err error
	if useStdin || trimmedFile == "-" {
		raw, err = io.ReadAll(io.LimitReader(factory.IOStreams.In, maxCredentialImportBytes+1))
		if err != nil {
			slog.Warn(
				"cli.auth.import_stdin_failed",
				"concern",
				"cmd.dispatch",
				"component",
				"cli",
				"err",
				err,
			)

			return nil, fmt.Errorf("read credential payload from stdin: %w", err)
		}
	} else {
		// #nosec G304 -- fromFile is an explicit operator-supplied CLI flag path.
		raw, err = os.ReadFile(trimmedFile)
		if err != nil {
			slog.Warn(
				"cli.auth.import_file_failed",
				"concern",
				"cmd.dispatch",
				"component",
				"cli",
				"path",
				trimmedFile,
				"err",
				err,
			)

			return nil, fmt.Errorf("read credential file %s: %w", trimmedFile, err)
		}
	}

	if len(raw) > maxCredentialImportBytes {
		return nil, errPayloadTooLarge
	}

	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, errEmptyPayload
	}

	return raw, nil
}

func writeProviderAuthOutput[T providerImportSummary | providerStatusSummary | logoutSummary | providerListSummary](
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	payload T,
	textBody string,
) error {
	if resolveFormat(cmd) == output.FormatJSON {
		encoder := json.NewEncoder(factory.IOStreams.Out)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(payload); err != nil {
			slog.WarnContext(
				ctx,
				"cli.auth.write_json_failed",
				"concern",
				"cmd.dispatch",
				"component",
				"cli",
			)

			return fmt.Errorf("encode auth JSON output: %w", err)
		}

		return nil
	}

	if err := response.WriteResult(ctx, factory.IOStreams.Out, textBody); err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.write_text_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("write auth output: %w", err)
	}

	return nil
}

func formatProviderImportSummary(summary providerImportSummary) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "profile: %s\n", summary.Profile)
	fmt.Fprintf(&builder, "status: %s\n", summary.Status)
	fmt.Fprintf(&builder, "source: %s\n", summary.Source)
	fmt.Fprintf(&builder, "path: %s\n", summary.Path)
	if summary.AccountID != "" {
		fmt.Fprintf(&builder, "account_id: %s\n", summary.AccountID)
	}

	if summary.ExpiresAt != nil {
		fmt.Fprintf(&builder, "expires_at: %s\n", summary.ExpiresAt.Format(time.RFC3339))
	}

	fmt.Fprintf(&builder, "has_refresh_token: %v\n", summary.HasRefreshToken)

	return builder.String()
}

func formatProviderStatusSummary(summary providerStatusSummary) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "profile: %s\n", summary.Profile)
	fmt.Fprintf(&builder, "authenticated: %v\n", summary.Authenticated)
	if summary.Source != "" {
		fmt.Fprintf(&builder, "source: %s\n", summary.Source)
	}

	if summary.Path != "" {
		fmt.Fprintf(&builder, "path: %s\n", summary.Path)
	}

	if summary.AccountID != "" {
		fmt.Fprintf(&builder, "account_id: %s\n", summary.AccountID)
	}

	if summary.AuthMode != "" {
		fmt.Fprintf(&builder, "auth_mode: %s\n", summary.AuthMode)
	}

	if summary.ExpiresAt != nil {
		fmt.Fprintf(&builder, "expires_at: %s\n", summary.ExpiresAt.Format(time.RFC3339))
	}

	fmt.Fprintf(&builder, "has_refresh_token: %v\n", summary.HasRefreshToken)

	return builder.String()
}

func formatProviderListSummary(summary providerListSummary) string {
	if len(summary.Profiles) == 0 {
		return "profiles: none\n"
	}

	var builder strings.Builder

	for _, entry := range summary.Profiles {
		fmt.Fprintf(&builder, "profile: %s\n", entry.Profile)
		fmt.Fprintf(&builder, "  path: %s\n", entry.Path)
		if entry.AccountID != "" {
			fmt.Fprintf(&builder, "  account_id: %s\n", entry.AccountID)
		}

		if entry.AuthMode != "" {
			fmt.Fprintf(&builder, "  auth_mode: %s\n", entry.AuthMode)
		}

		if entry.ExpiresAt != nil {
			fmt.Fprintf(&builder, "  expires_at: %s\n", entry.ExpiresAt.Format(time.RFC3339))
		}

		fmt.Fprintf(&builder, "  has_refresh_token: %v\n", entry.HasRefreshToken)
	}

	return builder.String()
}
