package auth

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/config"
)

type codexDeps struct {
	stateDir func() string
}

func defaultCodexDeps() codexDeps {
	return codexDeps{
		stateDir: config.DefaultStateDir,
	}
}

func newCodexCmd(factory *cli.Factory, deps codexDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "codex",
		Short: "Manage named Codex login profiles for Clyde",
		Long: "Import, inspect, list, or remove named Codex auth.json profiles " +
			"stored under Clyde's state directory. The default profile " +
			"continues reading the configured auth_file (~/.codex/auth.json) " +
			"without modification.",
		Example: "clyde auth codex status\n" +
			"clyde auth codex import --profile work --from-file ~/.codex/auth.json\n" +
			"clyde auth codex list",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		newCodexImportCmd(factory, deps),
		newCodexStatusCmd(factory, deps),
		newCodexLogoutCmd(factory, deps),
		newCodexListCmd(factory, deps),
	)

	return cmd
}

func newCodexImportCmd(factory *cli.Factory, deps codexDeps) *cobra.Command {
	var profileName string
	var fromFile string
	var useStdin bool

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import a Codex auth.json file into a named profile",
		Long: "Validate and store a Codex auth.json payload under Clyde's " +
			"state directory with 0600 permissions. Requires a named --profile " +
			"so ~/.codex/auth.json remains untouched.",
		Example: "clyde auth codex import --profile work --from-file ./auth.json\n" +
			"clyde auth codex import --profile work --stdin",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCodexImport(
				cmd.Context(),
				factory,
				cmd,
				deps,
				profileName,
				fromFile,
				useStdin,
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
		"path to a Codex auth.json file (or \"-\" for stdin)",
	)
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "read the Codex auth.json payload from stdin")

	return cmd
}

func newCodexStatusCmd(factory *cli.Factory, deps codexDeps) *cobra.Command {
	var profileName string

	cmd := &cobra.Command{
		Use:   subcmdStatus,
		Short: "Show Codex authentication status",
		Long: "Inspect the active Codex auth.json file path, account ID, auth " +
			"mode, expiry, and refresh token presence without printing secret " +
			"values.",
		Example: "clyde auth codex status\n" +
			"clyde auth codex status --profile work\n" +
			"clyde auth codex status --output-format json",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCodexStatus(cmd.Context(), factory, cmd, deps, profileName)
		},
	}
	addProfileFlag(cmd, &profileName)

	return cmd
}

func newCodexLogoutCmd(factory *cli.Factory, deps codexDeps) *cobra.Command {
	var profileName string

	cmd := &cobra.Command{
		Use:   subcmdLogout,
		Short: "Remove a named Codex login profile",
		Long: "Delete a named Codex auth.json file under Clyde's state " +
			"directory. ~/.codex/auth.json remains untouched.",
		Example: "clyde auth codex logout --profile work",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCodexLogout(cmd.Context(), factory, cmd, deps, profileName)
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

func newCodexListCmd(factory *cli.Factory, deps codexDeps) *cobra.Command {
	return &cobra.Command{
		Use:   subcmdList,
		Short: "List stored named Codex login profiles",
		Long: "List all named Codex login profiles stored under Clyde's state " +
			"directory without printing secret token values.",
		Example: "clyde auth codex list\nclyde auth codex list --output-format json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCodexList(cmd.Context(), factory, cmd, deps)
		},
	}
}

func runCodexImport(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps codexDeps,
	rawProfile string,
	fromFile string,
	useStdin bool,
) error {
	profile, err := requireNamedProfile(rawProfile, "Codex")
	if err != nil {
		return err
	}

	payload, err := readCredentialImportBytes(factory, fromFile, useStdin)
	if err != nil {
		return err
	}

	writtenPath, metadata, err := adaptercodex.WriteProfile(deps.stateDir(), profile, payload)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.codex.import_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
			"profile",
			profile.String(),
		)

		return fmt.Errorf("import Codex profile %q: %w", profile, err)
	}

	summary := providerImportSummary{
		Profile:         profile.String(),
		Status:          statusAuthenticated,
		Source:          "clyde:" + profile.String(),
		Path:            writtenPath,
		AccountID:       metadata.AccountID,
		ExpiresAt:       optionalTime(metadata.ExpiresAt),
		HasRefreshToken: metadata.HasRefreshToken,
	}

	return writeProviderAuthOutput(ctx, factory, cmd, summary, formatProviderImportSummary(summary))
}

func runCodexStatus(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps codexDeps,
	rawProfile string,
) error {
	profile, err := authprofile.ResolveCLIProfileID(rawProfile)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.codex.invalid_profile",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
			"err",
			err,
		)

		return fmt.Errorf("invalid Codex profile: %w", err)
	}

	cfg, err := loadAuthConfig(ctx, factory)
	if err != nil {
		return err
	}

	var targetPath string
	sourceLabel := "default_auth_file"
	if profile == authprofile.DefaultProfile {
		targetPath = adaptercodex.ResolveDefaultAuthFilePath(cfg.Adapter.Codex.AuthFile)
	} else {
		targetPath, err = adaptercodex.ProfileAuthFilePath(deps.stateDir(), profile)
		if err != nil {
			slog.WarnContext(
				ctx,
				"cli.auth.codex.profile_path_failed",
				"concern",
				"cmd.dispatch",
				"component",
				"cli",
				"profile",
				profile.String(),
				"err",
				err,
			)

			return fmt.Errorf("resolve Codex profile path: %w", err)
		}

		sourceLabel = "clyde:" + profile.String()
	}

	summary := providerStatusSummary{
		Profile:         profile.String(),
		Authenticated:   false,
		Source:          "",
		Path:            targetPath,
		AccountID:       "",
		AuthMode:        "",
		ExpiresAt:       nil,
		HasRefreshToken: false,
	}

	metadata, found, inspectErr := adaptercodex.InspectAuthFile(targetPath)
	if inspectErr == nil && found && metadata.HasAccessToken {
		summary.Authenticated = true
		summary.Source = sourceLabel
		summary.AccountID = metadata.AccountID
		summary.AuthMode = metadata.AuthMode
		summary.ExpiresAt = optionalTime(metadata.ExpiresAt)
		summary.HasRefreshToken = metadata.HasRefreshToken
	}

	return writeProviderAuthOutput(ctx, factory, cmd, summary, formatProviderStatusSummary(summary))
}

func runCodexLogout(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps codexDeps,
	rawProfile string,
) error {
	profile, err := requireNamedProfile(rawProfile, "Codex")
	if err != nil {
		return err
	}

	stateDir := deps.stateDir()
	targetPath, err := adaptercodex.ProfileAuthFilePath(stateDir, profile)
	if err != nil {
		return fmt.Errorf("resolve Codex profile path: %w", err)
	}

	removed, err := adaptercodex.DeleteProfile(stateDir, profile)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.codex.logout_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
			"profile",
			profile.String(),
		)

		return fmt.Errorf("remove Codex profile %q: %w", profile, err)
	}

	summary := logoutSummary{
		Profile: profile.String(),
		Removed: removed,
		Path:    targetPath,
	}

	return writeProviderAuthOutput(ctx, factory, cmd, summary, formatLogoutSummary(summary))
}

func runCodexList(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps codexDeps,
) error {
	stateDir := deps.stateDir()
	profiles, err := adaptercodex.ListProfiles(stateDir)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.codex.list_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("list Codex login profiles: %w", err)
	}

	entries := make([]providerProfileEntry, 0, len(profiles))
	for _, profile := range profiles {
		targetPath, pathErr := adaptercodex.ProfileAuthFilePath(stateDir, profile)
		if pathErr != nil {
			return fmt.Errorf("resolve Codex profile path: %w", pathErr)
		}

		entry := providerProfileEntry{
			Profile:         profile.String(),
			Path:            targetPath,
			AccountID:       "",
			AuthMode:        "",
			ExpiresAt:       nil,
			HasRefreshToken: false,
		}

		metadata, found, inspectErr := adaptercodex.InspectAuthFile(targetPath)
		if inspectErr == nil && found {
			entry.AccountID = metadata.AccountID
			entry.AuthMode = metadata.AuthMode
			entry.ExpiresAt = optionalTime(metadata.ExpiresAt)
			entry.HasRefreshToken = metadata.HasRefreshToken
		}

		entries = append(entries, entry)
	}

	summary := providerListSummary{Profiles: entries}

	return writeProviderAuthOutput(ctx, factory, cmd, summary, formatProviderListSummary(summary))
}
