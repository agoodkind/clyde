package daemon_test

import (
	"fmt"
	"os"
	"testing"

	"goodkind.io/clyde/internal/testcli"
	"goodkind.io/clyde/internal/xdgtest"
)

// TestMain runs the package tests with Clyde state and cache directories under a temporary root.
func TestMain(m *testing.M) {
	status := xdgtest.Main(m)
	if err := testcli.Cleanup(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Remove Clyde test executable: %v\n", err)
		status = 1
	}

	os.Exit(status)
}
