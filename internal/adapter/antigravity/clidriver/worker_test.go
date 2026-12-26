package clidriver

import (
	"errors"
	"testing"

	"goodkind.io/clyde/internal/config"
)

func TestStorageCannotUseNormalProfile(t *testing.T) {
	t.Parallel()

	for _, cli := range []config.AdapterCLITransportConfig{
		{AppDataDir: "antigravity-cli"},
		{Args: []string{"--app-data-dir=antigravity-cli"}},
		{Args: []string{"--app_data_dir", "antigravity-cli"}},
		{Args: []string{"--gemini-dir", "other"}},
	} {
		_, err := NewDriver(DriverDeps{Config: config.AdapterAntigravity{CLI: cli}})
		if !errors.Is(err, errStorageOverride) {
			t.Fatalf("accepted conflicting storage: %+v, %v", cli, err)
		}
	}
}
