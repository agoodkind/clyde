// Command ci-auto-update tests Clyde's automatic updates.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"

	"goodkind.io/clyde/internal/ciautoupdate"
)

const interruptExitCode = 130

func main() {
	if err := ciautoupdate.Run(); err != nil {
		slog.Error("auto-update check failed", "component", "ci.auto_update", "err", err)
		if errors.Is(err, context.Canceled) {
			os.Exit(interruptExitCode)
		}

		os.Exit(1)
	}
}
