package adapter_test

import (
	"fmt"
	"os"
	"testing"
)

const adapterTokenEnv = "CLYDE_ADAPTER_TOKEN"

// TestMain clears CLYDE_ADAPTER_TOKEN before running package tests.
func TestMain(m *testing.M) {
	err := os.Unsetenv(adapterTokenEnv)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Unset %s: %v\n", adapterTokenEnv, err)
		os.Exit(1)
	}

	os.Exit(m.Run())
}
