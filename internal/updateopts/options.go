// Package updateopts adapts Clyde build identity to selfupdate options.
package updateopts

import (
	"context"
	"log/slog"
	"net/http"

	"goodkind.io/gklog/version"
	"goodkind.io/go-makefile/selfupdate"
)

const binaryName = "clyde"

// Local builds can have an exact release tag even with a clean checkout.
// Make sets this marker only for development binaries.
var localBuild string

// Overrides carries operation-specific update settings.
type Overrides struct {
	Client      *http.Client
	InstallPath string
	DryRun      bool
	Log         *slog.Logger
}

// NetworkOptions builds options for a network operation.
func NetworkOptions(_ context.Context, overrides Overrides) selfupdate.Options {
	return Options(overrides)
}

// Options builds selfupdate options for Clyde while leaving state and cache
// paths to the library defaults.
func Options(overrides Overrides) selfupdate.Options {
	return selfupdate.Options{
		Config: selfupdate.Config{
			Repo:             "agoodkind/clyde",
			Binary:           binaryName,
			DarwinImage:      binaryName,
			DarwinMember:     binaryName,
			CurrentVersion:   version.Version,
			CurrentCommit:    version.Commit,
			CurrentBuildHash: version.BuildHash(),
			CurrentDirty: localBuild == "true" ||
				isLocalBuild(version.Version, version.Dirty == "true"),
			AllowPrerelease:   nil,
			Interval:          0,
			SignerWorkflowURI: "",
			APIBaseURL:        "",
			APIBaseURLEnv:     "",
			AuthToken:         "",
			WebBaseURL:        "",
			WebBaseURLEnv:     "",
			ValidateEnv:       nil,
			MaxDownloadBytes:  0,
			MaxBinaryBytes:    0,
			ValidateArgs:      []string{"--version"},
			ValidateMatch:     "clyde version",
		},
		Client:         overrides.Client,
		InstallPath:    overrides.InstallPath,
		CacheDir:       "",
		StatePath:      "",
		DryRun:         overrides.DryRun,
		Log:            overrides.Log,
		RequiredAssets: nil,
		ChecksumsAsset: "",
		ExpectedCommit: "",
	}
}
