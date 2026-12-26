package auth

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/spf13/cobra"

	adapteranthropic "goodkind.io/clyde/internal/adapter/anthropic"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/config"
	claudeoauthcredentials "goodkind.io/clyde/internal/providers/claude/oauthcredentials"
)

type anthropicDeps struct {
	stateDir func() string
}

func defaultAnthropicDeps() anthropicDeps {
	return anthropicDeps{
		stateDir: config.DefaultStateDir,
	}
}

func newAnthropicCmd(factory *cli.Factory, deps anthropicDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "anthropic",
		Short: "Manage named Anthropic Claude login profiles for Clyde",
		Long: "Import, inspect, list, or remove named Claude OAuth credential " +
			"profiles stored under Clyde's state directory. The default profile " +
			"continues reading Claude Code's existing Keychain or file login " +
			"without modification.",
		Example: "clyde auth anthropic status\n" +
			"clyde auth anthropic import --profile work --from-file ~/.claude/.credentials.json\n" +
			"clyde auth anthropic list",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		newAnthropicImportCmd(factory, deps),
		newAnthropicStatusCmd(factory, deps),
		newAnthropicLogoutCmd(factory, deps),
		newAnthropicListCmd(factory, deps),
	)

	return cmd
}

func newAnthropicImportCmd(factory *cli.Factory, deps anthropicDeps) *cobra.Command {
	var profileName string
	var fromFile string
	var useStdin bool
	var accountUUID string

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import a Claude credentials JSON file into a named profile",
		Long: "Store a Claude credentials JSON document containing " +
			"claudeAiOauth tokens under Clyde's state directory with 0600 " +
			"permissions. Requires a named --profile so Claude Code's default " +
			"login remains untouched.",
		Example: "clyde auth anthropic import --profile work --from-file ./credentials.json\n" +
			"clyde auth anthropic import --profile work --stdin",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAnthropicImport(
				cmd.Context(),
				factory,
				cmd,
				deps,
				profileName,
				fromFile,
				useStdin,
				accountUUID,
			)
		},
	}
	cmd.Flags().StringVar(
		&profileName,
		"profile",
		"",
		"named login profile identifier (required; cannot be \"default\")",
	)
	cmd.Flags().StringVar(
		&fromFile,
		"from-file",
		"",
		"path to a Claude credentials JSON file (or \"-\" for stdin)",
	)
	cmd.Flags().BoolVar(
		&useStdin,
		"stdin",
		false,
		"read the Claude credentials JSON payload from stdin",
	)
	cmd.Flags().StringVar(
		&accountUUID,
		"account-uuid",
		"",
		"optional Anthropic account UUID to persist on this named profile",
	)

	return cmd
}

func newAnthropicStatusCmd(factory *cli.Factory, deps anthropicDeps) *cobra.Command {
	var profileName string

	cmd := &cobra.Command{
		Use:   subcmdStatus,
		Short: "Show Anthropic Claude authentication status",
		Long: "Inspect the active Claude OAuth credential source, expiry, and " +
			"refresh token presence without printing secret values.",
		Example: "clyde auth anthropic status\n" +
			"clyde auth anthropic status --profile work\n" +
			"clyde auth anthropic status --output-format json",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAnthropicStatus(cmd.Context(), factory, cmd, deps, profileName)
		},
	}
	addProfileFlag(cmd, &profileName)

	return cmd
}

func newAnthropicLogoutCmd(factory *cli.Factory, deps anthropicDeps) *cobra.Command {
	var profileName string

	cmd := &cobra.Command{
		Use:   subcmdLogout,
		Short: "Remove a named Anthropic Claude login profile",
		Long: "Delete a named Claude credential file under Clyde's state " +
			"directory. Claude Code's Keychain entries and ~/.claude files " +
			"remain untouched.",
		Example: "clyde auth anthropic logout --profile work",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAnthropicLogout(cmd.Context(), factory, cmd, deps, profileName)
		},
	}
	cmd.Flags().StringVar(
		&profileName,
		"profile",
		"",
		"named login profile identifier (required; cannot be \"default\")",
	)

	return cmd
}

func newAnthropicListCmd(factory *cli.Factory, deps anthropicDeps) *cobra.Command {
	return &cobra.Command{
		Use:   subcmdList,
		Short: "List stored named Anthropic Claude login profiles",
		Long: "List all named Claude OAuth login profiles stored under " +
			"Clyde's state directory without printing secret token values.",
		Example: "clyde auth anthropic list\nclyde auth anthropic list --output-format json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAnthropicList(cmd.Context(), factory, cmd, deps)
		},
	}
}

func runAnthropicImport(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps anthropicDeps,
	rawProfile string,
	fromFile string,
	useStdin bool,
	accountUUID string,
) error {
	profile, err := requireNamedProfile(rawProfile, "Anthropic")
	if err != nil {
		return err
	}

	payload, err := readCredentialImportBytes(factory, fromFile, useStdin)
	if err != nil {
		return err
	}

	writtenPath, doc, err := claudeoauthcredentials.WriteProfileWithAccountUUID(
		deps.stateDir(),
		profile,
		payload,
		accountUUID,
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.anthropic.import_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
			"profile",
			profile.String(),
		)

		return fmt.Errorf("import Anthropic profile %q: %w", profile, err)
	}

	var expiresAt *time.Time
	hasRefresh := false
	resolvedAccountID := ""
	if doc != nil {
		resolvedAccountID = doc.AccountUUID
		if doc.ClaudeAIOauth != nil {
			hasRefresh = strings.TrimSpace(doc.ClaudeAIOauth.RefreshToken) != ""
			if doc.ClaudeAIOauth.ExpiresAt != 0 {
				expiresAt = optionalTime(time.UnixMilli(doc.ClaudeAIOauth.ExpiresAt))
			}
		}
	}

	summary := providerImportSummary{
		Profile:         profile.String(),
		Status:          statusAuthenticated,
		Source:          "clyde:" + profile.String(),
		Path:            writtenPath,
		AccountID:       resolvedAccountID,
		ExpiresAt:       expiresAt,
		HasRefreshToken: hasRefresh,
	}

	return writeProviderAuthOutput(ctx, factory, cmd, summary, formatProviderImportSummary(summary))
}

func runAnthropicStatus(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps anthropicDeps,
	rawProfile string,
) error {
	profile, err := authprofile.ResolveCLIProfileID(rawProfile)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.anthropic.invalid_profile",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
			"err",
			err,
		)

		return fmt.Errorf("invalid Anthropic profile: %w", err)
	}

	cfg, err := loadAuthConfig(ctx, factory)
	if err != nil {
		return err
	}

	stateDir := deps.stateDir()
	profilePath := ""
	if profile != authprofile.DefaultProfile {
		profilePath, err = claudeoauthcredentials.ProfilePath(stateDir, profile)
		if err != nil {
			slog.WarnContext(
				ctx,
				"cli.auth.anthropic.profile_path_failed",
				"concern",
				"cmd.dispatch",
				"component",
				"cli",
				"profile",
				profile.String(),
				"err",
				err,
			)

			return fmt.Errorf("resolve Anthropic profile path: %w", err)
		}
	}

	manager, err := adapteranthropic.NewProfileAuthManager(
		cfg.Adapter.Anthropic.OAuth,
		stateDir,
		profile,
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.anthropic.manager_init_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
			"profile",
			profile.String(),
			"err",
			err,
		)

		return fmt.Errorf("initialize Anthropic auth manager: %w", err)
	}

	summary := providerStatusSummary{
		Profile:         profile.String(),
		Authenticated:   false,
		Source:          "",
		Path:            profilePath,
		AccountID:       "",
		AuthMode:        "",
		ExpiresAt:       nil,
		HasRefreshToken: false,
	}

	status, found, inspectErr := manager.Inspect(ctx)
	if inspectErr == nil && found {
		summary.Authenticated = status.AccessTokenPresent && !status.Expired
		summary.Source = status.Source
		summary.ExpiresAt = optionalTime(status.ExpiresAt)
		summary.HasRefreshToken = status.HasRefreshToken
		if profile != authprofile.DefaultProfile {
			if accountID, idErr := manager.AccountID(ctx); idErr == nil {
				summary.AccountID = accountID
			}
		}
	}

	return writeProviderAuthOutput(ctx, factory, cmd, summary, formatProviderStatusSummary(summary))
}

func runAnthropicLogout(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps anthropicDeps,
	rawProfile string,
) error {
	profile, err := requireNamedProfile(rawProfile, "Anthropic")
	if err != nil {
		return err
	}

	stateDir := deps.stateDir()
	targetPath, err := claudeoauthcredentials.ProfilePath(stateDir, profile)
	if err != nil {
		return fmt.Errorf("resolve Anthropic profile path: %w", err)
	}

	removed, err := claudeoauthcredentials.DeleteProfile(stateDir, profile)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.anthropic.logout_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
			"profile",
			profile.String(),
		)

		return fmt.Errorf("remove Anthropic profile %q: %w", profile, err)
	}

	summary := logoutSummary{
		Profile: profile.String(),
		Removed: removed,
		Path:    targetPath,
	}

	return writeProviderAuthOutput(ctx, factory, cmd, summary, formatLogoutSummary(summary))
}

func runAnthropicList(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps anthropicDeps,
) error {
	stateDir := deps.stateDir()
	profiles, err := claudeoauthcredentials.ListProfiles(stateDir)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.anthropic.list_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("list Anthropic login profiles: %w", err)
	}

	entries := make([]providerProfileEntry, 0, len(profiles))
	for _, profile := range profiles {
		targetPath, pathErr := claudeoauthcredentials.ProfilePath(stateDir, profile)
		if pathErr != nil {
			return fmt.Errorf("resolve Anthropic profile path: %w", pathErr)
		}

		entry := providerProfileEntry{
			Profile:         profile.String(),
			Path:            targetPath,
			AccountID:       "",
			AuthMode:        "",
			ExpiresAt:       nil,
			HasRefreshToken: false,
		}

		doc, found, readErr := claudeoauthcredentials.ReadProfile(stateDir, profile)
		if readErr == nil && found && doc != nil {
			entry.AccountID = doc.AccountUUID
			if doc.ClaudeAIOauth != nil {
				entry.HasRefreshToken = strings.TrimSpace(doc.ClaudeAIOauth.RefreshToken) != ""
				if doc.ClaudeAIOauth.ExpiresAt != 0 {
					entry.ExpiresAt = optionalTime(time.UnixMilli(doc.ClaudeAIOauth.ExpiresAt))
				}
			}
		}

		entries = append(entries, entry)
	}

	summary := providerListSummary{Profiles: entries}

	return writeProviderAuthOutput(ctx, factory, cmd, summary, formatProviderListSummary(summary))
}
