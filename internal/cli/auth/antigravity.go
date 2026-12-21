package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	adapterantigravity "goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/cli/output"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/providers/antigravity/oauthcredentials"
	"goodkind.io/clyde/internal/providers/antigravity/oauthlogin"
	"goodkind.io/clyde/internal/response"
)

type antigravityDeps struct {
	stateDir         func() string
	platform         string
	httpClient       *http.Client
	authEndpoint     string
	tokenEndpoint    string
	userInfoEndpoint string
	openBrowser      func(ctx context.Context, authURL string) error
	now              func() time.Time
}

func defaultAntigravityDeps() antigravityDeps {
	return antigravityDeps{
		stateDir:         config.DefaultStateDir,
		platform:         "",
		httpClient:       nil,
		authEndpoint:     "",
		tokenEndpoint:    "",
		userInfoEndpoint: "",
		openBrowser:      nil,
		now:              nil,
	}
}

type loginSummary struct {
	Profile   string     `json:"profile"`
	Status    string     `json:"status"`
	Source    string     `json:"source"`
	Path      string     `json:"path"`
	Email     string     `json:"email,omitempty"`
	ProjectID string     `json:"project_id,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type statusSummary struct {
	Profile               string     `json:"profile"`
	Authenticated         bool       `json:"authenticated"`
	Source                string     `json:"source,omitempty"`
	ManagedTokenPath      string     `json:"managed_token_path"`
	OAuthClientConfigured bool       `json:"oauth_client_configured"`
	Email                 string     `json:"email,omitempty"`
	ProjectID             string     `json:"project_id,omitempty"`
	ExpiresAt             *time.Time `json:"expires_at,omitempty"`
	HasRefreshToken       bool       `json:"has_refresh_token"`
}

type logoutSummary struct {
	Profile string `json:"profile"`
	Removed bool   `json:"removed"`
	Path    string `json:"path"`
}

type profileListEntry struct {
	Profile         string     `json:"profile"`
	Path            string     `json:"path"`
	Email           string     `json:"email,omitempty"`
	ProjectID       string     `json:"project_id,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	HasRefreshToken bool       `json:"has_refresh_token"`
}

type listSummary struct {
	Profiles []profileListEntry `json:"profiles"`
}

func newAntigravityCmd(factory *cli.Factory, deps antigravityDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "antigravity",
		Short: "Manage Antigravity OAuth credentials for Clyde",
		Long: "Sign in to Google OAuth for Antigravity, inspect active " +
			"credential status, or remove Clyde's managed Antigravity token file.",
		Example: "clyde auth antigravity login\nclyde auth antigravity status",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		newAntigravityLoginCmd(factory, deps),
		newAntigravityStatusCmd(factory, deps),
		newAntigravityLogoutCmd(factory, deps),
		newAntigravityListCmd(factory, deps),
	)

	return cmd
}

func addProfileFlag(cmd *cobra.Command, target *string) {
	cmd.Flags().StringVar(
		target,
		"profile",
		authprofile.DefaultProfile.String(),
		"named login profile identifier (lowercase slug; defaults to \"default\")",
	)
}

func newAntigravityLoginCmd(factory *cli.Factory, deps antigravityDeps) *cobra.Command {
	var callbackPort int
	var noBrowser bool
	var profileName string

	cmd := &cobra.Command{
		Use:   "login",
		Short: "Sign in to Antigravity through Google OAuth",
		Long: "Start a Google OAuth 2.0 browser sign-in flow using the client " +
			"ID and client secret configured under [adapter.antigravity], " +
			"verify Code Assist project onboarding, and save tokens to Clyde's " +
			"state directory.",
		Example: "clyde auth antigravity login\n" +
			"clyde auth antigravity login --profile work\n" +
			"clyde auth antigravity login --callback-port 0\n" +
			"clyde auth antigravity login --no-browser",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAntigravityLogin(
				cmd.Context(),
				factory,
				cmd,
				deps,
				profileName,
				callbackPort,
				noBrowser,
			)
		},
	}
	addProfileFlag(cmd, &profileName)
	cmd.Flags().IntVar(
		&callbackPort,
		"callback-port",
		oauthlogin.DefaultCallbackPort,
		"loopback port for the OAuth callback listener (0 picks an ephemeral port)",
	)
	cmd.Flags().BoolVar(
		&noBrowser,
		"no-browser",
		false,
		"print the authorization URL and read the pasted redirect URL or code from stdin",
	)

	return cmd
}

func newAntigravityStatusCmd(factory *cli.Factory, deps antigravityDeps) *cobra.Command {
	var profileName string

	cmd := &cobra.Command{
		Use:   subcmdStatus,
		Short: "Show Antigravity authentication status",
		Long: "Inspect the active Antigravity OAuth credential source, " +
			"account email, Code Assist project ID, and token expiry without " +
			"printing secret values.",
		Example: "clyde auth antigravity status\n" +
			"clyde auth antigravity status --profile work\n" +
			"clyde auth antigravity status --output-format json",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAntigravityStatus(cmd.Context(), factory, cmd, deps, profileName)
		},
	}
	addProfileFlag(cmd, &profileName)

	return cmd
}

func newAntigravityLogoutCmd(factory *cli.Factory, deps antigravityDeps) *cobra.Command {
	var profileName string

	cmd := &cobra.Command{
		Use:   subcmdLogout,
		Short: "Remove Clyde's managed Antigravity OAuth token",
		Long: "Delete Clyde's managed Antigravity token file under Clyde's " +
			"state directory. Provider-owned Keychain entries and ~/.gemini " +
			"token files remain untouched.",
		Example: "clyde auth antigravity logout\nclyde auth antigravity logout --profile work",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAntigravityLogout(cmd.Context(), factory, cmd, deps, profileName)
		},
	}
	addProfileFlag(cmd, &profileName)

	return cmd
}

func newAntigravityListCmd(factory *cli.Factory, deps antigravityDeps) *cobra.Command {
	return &cobra.Command{
		Use:   subcmdList,
		Short: "List stored Antigravity login profiles",
		Long: "List all Antigravity OAuth login profiles stored under Clyde's " +
			"state directory without printing secret token values.",
		Example: "clyde auth antigravity list\nclyde auth antigravity list --output-format json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAntigravityList(cmd.Context(), factory, cmd, deps)
		},
	}
}

func runAntigravityLogin(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps antigravityDeps,
	rawProfile string,
	callbackPort int,
	noBrowser bool,
) error {
	profile, err := authprofile.ResolveCLIProfileID(rawProfile)
	if err != nil {
		return fmt.Errorf("invalid Antigravity profile: %w", err)
	}

	cfg, err := loadAuthConfig(ctx, factory)
	if err != nil {
		return err
	}

	settings := cfg.Adapter.Antigravity
	clientID, clientSecret, err := settings.ResolveOAuthClient()
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.antigravity.resolve_client_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("resolve Antigravity OAuth client: %w", err)
	}

	result, err := oauthlogin.Run(
		ctx,
		oauthlogin.LoginOptions{
			ClientID:              clientID,
			ClientSecret:          clientSecret,
			ConfiguredRedirectURI: settings.RedirectURI,
			CallbackPort:          callbackPort,
			NoBrowser:             noBrowser,
			Scopes:                oauthcredentials.Scopes(),
			AuthEndpoint:          deps.authEndpoint,
			TokenEndpoint:         deps.tokenEndpoint,
			UserInfoEndpoint:      deps.userInfoEndpoint,
			CallbackTimeout:       0,
			HTTPClient:            deps.httpClient,
			In:                    factory.IOStreams.In,
			Out:                   factory.IOStreams.Err,
			OpenBrowser:           deps.openBrowser,
			Now:                   deps.now,
			ResolveProject:        antigravityProjectResolver(settings, deps),
		},
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.antigravity.login_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("complete Antigravity OAuth login: %w", err)
	}

	writtenPath, err := oauthcredentials.WriteManagedProfileDocument(
		deps.stateDir(),
		profile,
		result.Document,
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.antigravity.save_token_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("save Antigravity OAuth token: %w", err)
	}

	summary := loginSummary{
		Profile:   profile.String(),
		Status:    statusAuthenticated,
		Source:    loginSourceLabel(profile),
		Path:      writtenPath,
		Email:     result.Document.Email,
		ProjectID: result.Document.ProjectID,
		ExpiresAt: optionalTime(result.Document.Token.Expiry),
	}

	return writeAuthOutput(ctx, factory, cmd, summary, formatLoginSummary(summary))
}

func loginSourceLabel(profile authprofile.ProfileID) string {
	if profile == authprofile.DefaultProfile {
		return oauthcredentials.ManagedSourceLabel
	}

	return oauthcredentials.ManagedSourceLabel + ":" + profile.String()
}

func antigravityProjectResolver(
	settings config.AdapterAntigravity,
	deps antigravityDeps,
) func(ctx context.Context, accessToken string) (string, error) {
	versions := adapterantigravity.NewVersionResolver(adapterantigravity.VersionResolverOptions{
		ConfiguredVersion: settings.ClientVersion,
		PlistPath:         "",
		ManifestURL:       "",
		HTTPClient:        nil,
		ReadPlist:         nil,
		Now:               deps.now,
		CacheTTL:          0,
	})

	return func(projectCtx context.Context, accessToken string) (string, error) {
		version, err := versions.Resolve(projectCtx)
		if err != nil {
			version = adapterantigravity.DefaultClientVersion
		}

		return adapterantigravity.EnsureProject(
			projectCtx,
			accessToken,
			adapterantigravity.OnboardOptions{
				HTTPClient:      deps.httpClient,
				BaseURL:         settings.ResolvedBaseURL(),
				Override:        settings.Project,
				UserAgent:       adapterantigravity.ClientUserAgent(version),
				Logger:          slog.Default(),
				PollInterval:    0,
				MaxPollAttempts: 0,
			},
		)
	}
}

func runAntigravityStatus(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps antigravityDeps,
	rawProfile string,
) error {
	profile, err := authprofile.ResolveCLIProfileID(rawProfile)
	if err != nil {
		return fmt.Errorf("invalid Antigravity profile: %w", err)
	}

	cfg, err := loadAuthConfig(ctx, factory)
	if err != nil {
		return err
	}

	settings := cfg.Adapter.Antigravity
	clientID, _, clientErr := settings.ResolveOAuthClient()
	stateDir := deps.stateDir()
	managedPath, err := oauthcredentials.ManagedProfileTokenPath(stateDir, profile)
	if err != nil {
		return fmt.Errorf("resolve Antigravity token path: %w", err)
	}

	summary := statusSummary{
		Profile:               profile.String(),
		Authenticated:         false,
		Source:                "",
		ManagedTokenPath:      managedPath,
		OAuthClientConfigured: clientErr == nil,
		Email:                 "",
		ProjectID:             "",
		ExpiresAt:             nil,
		HasRefreshToken:       false,
	}

	source, err := oauthcredentials.NewSourceWithOptions(oauthcredentials.SourceOptions{
		ConfiguredFile: settings.CredentialsFile,
		Platform:       deps.platform,
		StateDir:       stateDir,
		ClientID:       clientID,
		Profile:        profile,
	})
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.antigravity.init_source_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("initialize Antigravity credential source: %w", err)
	}

	doc, label, inspectErr := source.Inspect(ctx)
	if inspectErr == nil && doc != nil && doc.Token != nil {
		summary.Authenticated = true
		summary.Source = label
		summary.Email = doc.Email
		summary.ProjectID = doc.ProjectID
		summary.ExpiresAt = optionalTime(doc.Token.Expiry)
		summary.HasRefreshToken = strings.TrimSpace(doc.Token.RefreshToken) != ""
	}

	return writeAuthOutput(ctx, factory, cmd, summary, formatStatusSummary(summary))
}

func runAntigravityLogout(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps antigravityDeps,
	rawProfile string,
) error {
	profile, err := authprofile.ResolveCLIProfileID(rawProfile)
	if err != nil {
		return fmt.Errorf("invalid Antigravity profile: %w", err)
	}

	stateDir := deps.stateDir()
	targetPath, err := oauthcredentials.ManagedProfileTokenPath(stateDir, profile)
	if err != nil {
		return fmt.Errorf("resolve Antigravity token path: %w", err)
	}

	removed, err := oauthcredentials.RemoveManagedProfileDocument(stateDir, profile)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.antigravity.logout_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("remove managed Antigravity OAuth token: %w", err)
	}

	summary := logoutSummary{
		Profile: profile.String(),
		Removed: removed,
		Path:    targetPath,
	}

	return writeAuthOutput(ctx, factory, cmd, summary, formatLogoutSummary(summary))
}

func runAntigravityList(
	ctx context.Context,
	factory *cli.Factory,
	cmd *cobra.Command,
	deps antigravityDeps,
) error {
	stateDir := deps.stateDir()
	profiles, err := oauthcredentials.ListManagedProfiles(stateDir)
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.antigravity.list_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("list Antigravity login profiles: %w", err)
	}

	entries := make([]profileListEntry, 0, len(profiles))
	for _, profile := range profiles {
		targetPath, pathErr := oauthcredentials.ManagedProfileTokenPath(stateDir, profile)
		if pathErr != nil {
			return fmt.Errorf("resolve Antigravity profile path: %w", pathErr)
		}

		entry := profileListEntry{
			Profile:         profile.String(),
			Path:            targetPath,
			Email:           "",
			ProjectID:       "",
			ExpiresAt:       nil,
			HasRefreshToken: false,
		}

		store, storeErr := oauthcredentials.NewManagedProfileStore(stateDir, profile, "")
		if storeErr != nil {
			return fmt.Errorf("open Antigravity profile store: %w", storeErr)
		}

		doc, readErr := store.Read(ctx)
		if readErr == nil && doc != nil && doc.Token != nil {
			entry.Email = doc.Email
			entry.ProjectID = doc.ProjectID
			entry.ExpiresAt = optionalTime(doc.Token.Expiry)
			entry.HasRefreshToken = strings.TrimSpace(doc.Token.RefreshToken) != ""
		}

		entries = append(entries, entry)
	}

	summary := listSummary{Profiles: entries}

	return writeAuthOutput(ctx, factory, cmd, summary, formatListSummary(summary))
}

func loadAuthConfig(ctx context.Context, factory *cli.Factory) (*config.Config, error) {
	if factory != nil && factory.Config != nil {
		cfg, err := factory.Config()
		if err != nil {
			slog.WarnContext(
				ctx,
				"cli.auth.antigravity.config_load_failed",
				"concern",
				"cmd.dispatch",
				"component",
				"cli",
			)

			return nil, fmt.Errorf("load Clyde configuration: %w", err)
		}

		return cfg, nil
	}

	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		slog.WarnContext(
			ctx,
			"cli.auth.antigravity.config_load_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return nil, fmt.Errorf("load Clyde configuration: %w", err)
	}

	return cfg, nil
}

func optionalTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}

	utc := value.UTC()

	return &utc
}

func resolveFormat(cmd *cobra.Command) output.Format {
	flag := cmd.InheritedFlags().Lookup(output.FlagName)
	if flag == nil {
		return output.FormatText
	}

	format, err := output.ParseFormat(flag.Value.String())
	if err != nil {
		return output.FormatText
	}

	return format
}

func writeAuthOutput[T loginSummary | statusSummary | logoutSummary | listSummary](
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
				"cli.auth.antigravity.write_json_failed",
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
			"cli.auth.antigravity.write_text_failed",
			"concern",
			"cmd.dispatch",
			"component",
			"cli",
		)

		return fmt.Errorf("write auth output: %w", err)
	}

	return nil
}

func formatLoginSummary(summary loginSummary) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "profile: %s\n", summary.Profile)
	fmt.Fprintf(&builder, "status: %s\n", summary.Status)
	fmt.Fprintf(&builder, "source: %s\n", summary.Source)
	fmt.Fprintf(&builder, "path: %s\n", summary.Path)
	if summary.Email != "" {
		fmt.Fprintf(&builder, "email: %s\n", summary.Email)
	}

	if summary.ProjectID != "" {
		fmt.Fprintf(&builder, "project_id: %s\n", summary.ProjectID)
	}

	if summary.ExpiresAt != nil {
		fmt.Fprintf(&builder, "expires_at: %s\n", summary.ExpiresAt.Format(time.RFC3339))
	}

	return builder.String()
}

func formatStatusSummary(summary statusSummary) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "profile: %s\n", summary.Profile)
	fmt.Fprintf(&builder, "authenticated: %v\n", summary.Authenticated)
	fmt.Fprintf(&builder, "oauth_client_configured: %v\n", summary.OAuthClientConfigured)
	fmt.Fprintf(&builder, "managed_token_path: %s\n", summary.ManagedTokenPath)
	if summary.Source != "" {
		fmt.Fprintf(&builder, "source: %s\n", summary.Source)
	}

	if summary.Email != "" {
		fmt.Fprintf(&builder, "email: %s\n", summary.Email)
	}

	if summary.ProjectID != "" {
		fmt.Fprintf(&builder, "project_id: %s\n", summary.ProjectID)
	}

	if summary.ExpiresAt != nil {
		fmt.Fprintf(&builder, "expires_at: %s\n", summary.ExpiresAt.Format(time.RFC3339))
	}

	fmt.Fprintf(&builder, "has_refresh_token: %v\n", summary.HasRefreshToken)

	return builder.String()
}

func formatLogoutSummary(summary logoutSummary) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "profile: %s\n", summary.Profile)
	fmt.Fprintf(&builder, "removed: %v\n", summary.Removed)
	fmt.Fprintf(&builder, "path: %s\n", summary.Path)

	return builder.String()
}

func formatListSummary(summary listSummary) string {
	if len(summary.Profiles) == 0 {
		return "profiles: none\n"
	}

	var builder strings.Builder

	for _, entry := range summary.Profiles {
		fmt.Fprintf(&builder, "profile: %s\n", entry.Profile)
		fmt.Fprintf(&builder, "  path: %s\n", entry.Path)
		if entry.Email != "" {
			fmt.Fprintf(&builder, "  email: %s\n", entry.Email)
		}

		if entry.ProjectID != "" {
			fmt.Fprintf(&builder, "  project_id: %s\n", entry.ProjectID)
		}

		if entry.ExpiresAt != nil {
			fmt.Fprintf(&builder, "  expires_at: %s\n", entry.ExpiresAt.Format(time.RFC3339))
		}

		fmt.Fprintf(&builder, "  has_refresh_token: %v\n", entry.HasRefreshToken)
	}

	return builder.String()
}
