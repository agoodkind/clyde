package daemon_test

import (
	"fmt"
	"os"
	"testing"

	"goodkind.io/clyde/internal/testcli"
	"goodkind.io/clyde/internal/xdgtest"
)

const adapterTokenEnv = "CLYDE_ADAPTER_TOKEN"

// TestMain clears CLYDE_ADAPTER_TOKEN and isolates XDG directories for tests.
func TestMain(m *testing.M) {
	err := os.Unsetenv(adapterTokenEnv)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Unset %s: %v\n", adapterTokenEnv, err)
		os.Exit(1)
	}

	status := xdgtest.Main(m)
	if err := testcli.Cleanup(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Remove Clyde test executable: %v\n", err)
		status = 1
	}

	os.Exit(status)
}
