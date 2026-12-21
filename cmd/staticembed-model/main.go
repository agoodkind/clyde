// Command staticembed-model prepares the model files for compilation.
// It verifies cached files against the manifest and downloads replacements
// from the pinned revision. A replacement must pass SHA-256 verification
// before the command renames it into place.
package main

import (
	"log/slog"
	"os"

	"goodkind.io/clyde/internal/conversation/staticembed/modelfetch"
)

func main() {
	slog.Info(
		"staticembed_model.started",
		"component",
		"staticembed-model",
		"directory",
		modelfetch.ModelDirectory,
	)
	os.Exit(modelfetch.RunMain())
}
