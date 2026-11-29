//go:build clyde_unit

package daemon_test

import (
	"os"
	"testing"

	"goodkind.io/clyde/internal/xdgtest"
)

// TestMain runs the package tests with Clyde state and cache directories under a temporary root.
func TestMain(m *testing.M) {
	os.Exit(xdgtest.Main(m))
}
