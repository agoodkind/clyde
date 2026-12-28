// Command clyde owns Clyde-specific commands for transcript search, export,
// daemon, MITM, logs, and MCP.
package main

import (
	"log/slog"
	"os"

	cliRoot "goodkind.io/clyde/internal/cli/root"
	_ "goodkind.io/clyde/internal/providers/antigravity/mitmcontrib"
	_ "goodkind.io/clyde/internal/providers/claude/mitmcontrib"
	_ "goodkind.io/clyde/internal/providers/codex/mitmcontrib"
	_ "goodkind.io/clyde/internal/providers/conductor/mitmcontrib"
	_ "goodkind.io/clyde/internal/providers/cursor/mitmcontrib"
)

func main() {
	slog.Debug("cli.main.entry", "concern", "cmd.dispatch", "component", "cli")
	os.Exit(cliRoot.Run())
}
