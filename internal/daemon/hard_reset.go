package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"goodkind.io/clyde/internal/adapter/anthropic"
	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/daemonsupervisor"
	"goodkind.io/clyde/internal/deploy"
	"goodkind.io/clyde/internal/homedir"
	"goodkind.io/clyde/internal/mitm/capture"
	antigravityoauthcredentials "goodkind.io/clyde/internal/providers/antigravity/oauthcredentials"
	"goodkind.io/clyde/internal/providers/claude/oauthcredentials"
	codexstore "goodkind.io/clyde/internal/providers/codex/store"
	cursorstore "goodkind.io/clyde/internal/providers/cursor/store"
	geministore "goodkind.io/clyde/internal/providers/gemini/store"
	zedstore "goodkind.io/clyde/internal/providers/zed/store"
	"goodkind.io/clyde/internal/slogger"
)

var errCaptureResetOutsideOwnership = errors.New("capture reset target is outside Clyde ownership")

type resetTarget struct {
	Path           string
	Root           string
	RemoveTree     bool
	AllowProtected bool
}

var errProtectedCredentialReset = errors.New("reset target overlaps protected credential data")

// HardResetScope names one Clyde-owned local data group.
type HardResetScope string

const (
	// HardResetScopeAll resets every default Clyde data group while preserving configuration.
	HardResetScopeAll HardResetScope = ""
	// HardResetScopeDB resets the Clyde database files.
	HardResetScopeDB HardResetScope = "db"
	// HardResetScopeState resets the Clyde runtime and state files.
	HardResetScopeState HardResetScope = "state"
	// HardResetScopeCache resets the derived Clyde conversation cache.
	HardResetScopeCache HardResetScope = "cache"
	// HardResetScopeConfig removes the Clyde configuration directory.
	HardResetScopeConfig HardResetScope = "config"
	// HardResetScopeHooks removes the Clyde hook state directory.
	HardResetScopeHooks HardResetScope = "hooks"
)

// HardResetOptions selects the Clyde-owned data removed by HardResetWithOptions.
type HardResetOptions struct{ Scope HardResetScope }

func daemonReloadLockPath() string {
	return filepath.Join(config.RuntimeDir(), "daemon.reload.lock")
}

func resetFileTarget(path, root string) resetTarget {
	return resetTarget{Path: path, Root: root, RemoveTree: false, AllowProtected: false}
}

func resetLogTarget(path, root string, removeTree bool) resetTarget {
	return resetTarget{Path: path, Root: root, RemoveTree: removeTree, AllowProtected: true}
}

func readRotatedLogTargets(state string) ([]resetTarget, error) {
	entries, err := os.ReadDir(state)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		slog.Warn(
			"daemon.hard_reset.state_logs_read_failed",
			"concern",
			"process.daemon.lifecycle",
			"path",
			state,
			"err",
			err,
		)

		return nil, fmt.Errorf("read Clyde state logs: %w", err)
	}

	targets := make([]resetTarget, 0)

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := strings.ToLower(entry.Name())
		isLog := strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.gz") ||
			strings.HasSuffix(name, ".log") ||
			strings.HasSuffix(name, ".log.gz")
		isClydeLog := strings.HasPrefix(name, "clyde-") || strings.HasPrefix(name, "codex") ||
			strings.HasPrefix(name, "anthropic") ||
			strings.HasPrefix(name, "audit") ||
			strings.HasPrefix(name, "daemon")
		if isLog && isClydeLog {
			targets = append(
				targets,
				resetLogTarget(filepath.Join(state, entry.Name()), state, false),
			)
		}
	}

	return targets, nil
}

// HardReset deletes only Clyde's local databases and derived index state, then
// reinstalls this executable through the native user service installer.
func HardReset(ctx context.Context, output io.Writer) (err error) {
	return HardResetWithOptions(ctx, output, HardResetOptions{Scope: HardResetScopeAll})
}

// HardResetWithOptions stops Clyde, removes the selected Clyde-owned data, and
// reinstalls the native service. The default scope preserves configuration.
func HardResetWithOptions(
	ctx context.Context,
	output io.Writer,
	options HardResetOptions,
) error {
	return hardResetWithOperations(ctx, output, options, nativeResetOperations())
}

func nativeResetOperations() resetOperations {
	return resetOperations{
		executable: os.Executable,
		processes:  hardResetProcesses,
		remove:     deploy.RemoveFromEnv,
		install:    installResetService,
	}
}

type resetOperations struct {
	executable func() (string, error)
	processes  func(context.Context, string) ([]resetProcess, error)
	remove     func(context.Context, func(string) (string, bool), io.Writer) error
	install    func(context.Context, func(string) (string, bool), io.Writer) error
}

func hardResetWithOperations(
	ctx context.Context,
	output io.Writer,
	options HardResetOptions,
	operations resetOperations,
) (err error) {
	slog.InfoContext(ctx, "daemon.hard_reset.started", "concern", "process.daemon.lifecycle")
	defer func() {
		if err != nil {
			slog.WarnContext(ctx, "daemon.hard_reset.failed", "concern", "process.daemon.lifecycle")
		}
	}()
	var cfg *config.Config
	if options.Scope != HardResetScopeConfig {
		cfg, err = config.LoadGlobalOrDefault()
		if err != nil {
			return fmt.Errorf("validate preserved config: %w", err)
		}
	}

	targets, err := hardResetTargetsForScope(ctx, cfg, options.Scope)
	if err != nil {
		return err
	}

	if err := printResetPlan(ctx, output, targets, cfg); err != nil {
		return err
	}

	executable, err := operations.executable()
	if err != nil {
		return fmt.Errorf("resolve current executable: %w", err)
	}

	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return fmt.Errorf("resolve current executable symlinks: %w", err)
	}

	lookup := func(key string) (string, bool) {
		if key == "INSTALL_BIN" {
			return executable, true
		}

		return os.LookupEnv(key)
	}
	processes, err := operations.processes(ctx, executable)
	if err != nil {
		return err
	}

	if err := operations.remove(ctx, lookup, output); err != nil {
		return fmt.Errorf("unregister Clyde before reset: %w", err)
	}

	if err := stopResetProcesses(ctx, processes); err != nil {
		return err
	}

	// The supervisor is now gone and cannot spawn replacements. Catch workers
	// it created during teardown, which have reparented to init by this point.
	remaining, err := operations.processes(ctx, executable)
	if err != nil {
		return err
	}

	if err := stopResetProcesses(ctx, remaining); err != nil {
		return err
	}

	if err := removeResetTargets(ctx, output, targets, cfg); err != nil {
		return err
	}

	if err := rebuildResetConversationIndex(ctx, output); err != nil {
		return err
	}

	if err := operations.install(ctx, lookup, output); err != nil {
		return fmt.Errorf("clyde data reset; native installation failed: %w", err)
	}

	_, _ = fmt.Fprintln(
		output,
		"Clyde data reset; native service installation and status check succeeded.",
	)

	return nil
}

func rebuildResetConversationIndex(ctx context.Context, output io.Writer) error {
	if err := RunInitialConversationIndex(
		ctx,
		output,
		func(completed int, total int) {
			_, _ = fmt.Fprintf(output, "Initial indexing: %d/%d conversations\n", completed, total)
		},
	); err != nil {
		slog.WarnContext(
			ctx,
			"daemon.hard_reset.initial_index_failed",
			"concern",
			"conversation.index",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("clyde data reset; initial conversation index failed: %w", err)
	}

	return nil
}

func removeResetTargets(
	ctx context.Context,
	output io.Writer,
	targets []resetTarget,
	cfg *config.Config,
) error {
	for _, target := range targets {
		// Recheck each target after shutdown because the daemon can replace
		// a checkpoint while it drains active work.
		if err := validateResetTarget(ctx, target, cfg); err != nil {
			return err
		}

		remove := os.Remove
		if target.RemoveTree {
			remove = os.RemoveAll
		}

		if err := remove(target.Path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}

			slog.WarnContext(
				ctx,
				"daemon.hard_reset.remove_failed",
				"path",
				target.Path,
				"err",
				err,
			)

			return fmt.Errorf("remove reset target %s: %w", target.Path, err)
		}

		_, _ = fmt.Fprintln(output, "Removed Clyde data:", target.Path)
	}

	return nil
}

func installResetService(
	ctx context.Context,
	lookup func(string) (string, bool),
	output io.Writer,
) error {
	if err := deploy.RunFromEnv(
		ctx,
		lookup,
		false,
		output,
		output,
		deploy.Fingerprints{
			Compiled:  CompiledSupervisorFingerprint,
			Running:   RunningSupervisorFingerprint,
			Readiness: ProbeReadiness,
		},
	); err != nil {
		slog.WarnContext(ctx, "daemon.hard_reset.install_failed", "err", err)

		return fmt.Errorf("run native service deployment: %w", err)
	}

	return nil
}

func hardResetTargetsForScope(
	ctx context.Context,
	cfg *config.Config,
	scope HardResetScope,
) (_ []resetTarget, err error) {
	defer func() {
		if err != nil {
			slog.Warn("daemon.hard_reset.inventory_rejected", "concern", "process.daemon.lifecycle")
		}
	}()
	state, cache, runtime := config.DefaultStateDir(), config.GlobalCacheDir(), config.RuntimeDir()
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve Clyde fallback log: %w", err)
	}

	fallbackLogRoot := filepath.Join(home, "Library", "Logs")

	cacheTargets := make([]resetTarget, 0)

	for _, path := range conversation.CacheFilePaths() {
		cacheTargets = append(cacheTargets, resetFileTarget(path, cache))
	}

	cacheTargets = append(cacheTargets, resetFileTarget(cursorstore.StockFilePath(cache), cache))

	stateTargets := stateResetTargets(state, runtime, fallbackLogRoot)
	rotatedLogs, err := readRotatedLogTargets(state)
	if err != nil {
		return nil, err
	}

	stateTargets = append(stateTargets, rotatedLogs...)
	if scope == HardResetScopeAll || scope == HardResetScopeState {
		socket, err := config.DaemonSocketPathFromGRPCAddress(cfg.Daemon.GRPCAddress)
		if err != nil {
			return nil, fmt.Errorf("resolve daemon reset socket: %w", err)
		}

		stateTargets = append(stateTargets, resetFileTarget(socket, runtime))
	}

	targets := make([]resetTarget, 0)
	switch scope {
	case HardResetScopeAll:
		targets = append(targets, cacheTargets...)
		targets = append(targets, stateTargets...)
	case HardResetScopeCache:
		targets = append(targets, cacheTargets...)
	case HardResetScopeState:
		targets = append(targets, stateTargets...)
	case HardResetScopeHooks:
		targets = append(
			targets,
			resetTarget{
				Path:           filepath.Join(state, "hooks"),
				Root:           state,
				RemoveTree:     true,
				AllowProtected: false,
			},
		)
	case HardResetScopeConfig:
		configDir := filepath.Dir(config.GlobalConfigPath())
		targets = append(
			targets,
			resetTarget{
				Path:           configDir,
				Root:           filepath.Dir(configDir),
				RemoveTree:     true,
				AllowProtected: true,
			},
		)
	case HardResetScopeDB:
	default:
		return nil, fmt.Errorf("unsupported hard-reset target %q", scope)
	}

	if scope == HardResetScopeAll || scope == HardResetScopeDB {
		captureTargets, captureErr := captureResetTargets(cfg, []string{state, cache, runtime})
		if captureErr != nil {
			return nil, captureErr
		}

		targets = append(targets, captureTargets...)
	}

	for _, target := range targets {
		if err := validateResetTarget(ctx, target, cfg); err != nil {
			return nil, err
		}
	}

	return targets, nil
}

func stateResetTargets(state string, runtime string, fallbackLogRoot string) []resetTarget {
	return []resetTarget{
		resetLogTarget(filepath.Join(fallbackLogRoot, "clyde-daemon.log"), fallbackLogRoot, false),
		resetLogTarget(filepath.Join(state, "logs"), state, true),
		resetLogTarget(filepath.Join(state, "mitm-launcher"), state, true),
		resetLogTarget(filepath.Join(state, "clyde-daemon.jsonl"), state, false),
		resetLogTarget(filepath.Join(state, "clyde-cli.jsonl"), state, false),
		resetLogTarget(filepath.Join(state, "codex.jsonl"), state, false),
		resetLogTarget(filepath.Join(state, "anthropic.jsonl"), state, false),
		resetLogTarget(filepath.Join(state, "audit.jsonl"), state, false),
		resetLogTarget(filepath.Join(state, "daemon.log"), state, false),
		resetFileTarget(filepath.Join(state, "clyde-cli.jsonl.lock"), state),
		resetFileTarget(filepath.Join(state, "clyde-daemon.jsonl.lock"), state),
		resetFileTarget(filepath.Join(state, "update.lock"), state),
		{Path: filepath.Join(state, "hooks"), Root: state, RemoveTree: true, AllowProtected: false},
		resetFileTarget(metricsRollupPath(), state),
		resetFileTarget(metricsRollupPath()+".lock", state),
		resetFileTarget(metricsRollupPath()+".tmp", state),
		resetFileTarget(metricsRollupCheckpointPath(), state),
		resetFileTarget(metricsRollupCheckpointPath()+".tmp", state),
		resetFileTarget(config.DaemonSocketPath(), runtime),
		resetFileTarget(daemonsupervisor.SocketPath(runtime), runtime),
		resetFileTarget(daemonReloadLockPath(), runtime),
	}
}

func captureResetTargets(cfg *config.Config, roots []string) ([]resetTarget, error) {
	captureFiles := []struct {
		path       string
		suffixes   []string
		removeTree bool
	}{
		{
			path:       cfg.MITM.CaptureStore.DBPath,
			suffixes:   []string{"", "-wal", "-shm", "-journal"},
			removeTree: false,
		},
		{
			path:       capture.StatePath(cfg.MITM.CaptureDir),
			suffixes:   []string{"", "-wal", "-shm"},
			removeTree: false,
		},
		{
			path:       capture.SegmentDirectory(cfg.MITM.CaptureDir),
			suffixes:   []string{""},
			removeTree: true,
		},
	}
	targets := make([]resetTarget, 0)

	for _, captureFile := range captureFiles {
		root := ""

		for _, candidate := range roots {
			if withinResetRoot(captureFile.path, candidate) {
				root = candidate
				break
			}
		}

		if root == "" {
			slog.Warn(
				"daemon.hard_reset.capture_target_outside_ownership",
				"concern",
				"process.daemon.lifecycle",
				"path",
				captureFile.path,
			)

			return nil, fmt.Errorf("%w: %s", errCaptureResetOutsideOwnership, captureFile.path)
		}

		for _, suffix := range captureFile.suffixes {
			targets = append(
				targets,
				resetTarget{
					Path:           captureFile.path + suffix,
					Root:           root,
					RemoveTree:     captureFile.removeTree,
					AllowProtected: false,
				},
			)
		}
	}

	return targets, nil
}

func printResetPlan(
	ctx context.Context,
	output io.Writer,
	targets []resetTarget,
	cfg *config.Config,
) error {
	removals, preserved, err := resetPlanPaths(ctx, targets, cfg)
	if err != nil {
		return err
	}

	if _, err := fmt.Fprintln(output, "Clyde hard reset removal targets:"); err != nil {
		slog.WarnContext(
			ctx,
			"daemon.hard_reset.plan_write_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("print hard reset removal targets: %w", err)
	}

	for _, path := range removals {
		if _, err := fmt.Fprintln(output, "  "+path); err != nil {
			slog.WarnContext(
				ctx,
				"daemon.hard_reset.plan_write_failed",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"section",
				"removals",
				"err",
				err,
			)

			return fmt.Errorf("print hard reset removal target: %w", err)
		}
	}

	if _, err := fmt.Fprintln(output, "Clyde hard reset preserved roots:"); err != nil {
		slog.WarnContext(
			ctx,
			"daemon.hard_reset.plan_write_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("print hard reset preserved roots: %w", err)
	}

	for _, root := range preserved {
		if _, err := fmt.Fprintln(output, "  "+root); err != nil {
			slog.WarnContext(
				ctx,
				"daemon.hard_reset.plan_write_failed",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"section",
				"preserved_roots",
				"err",
				err,
			)

			return fmt.Errorf("print hard reset preserved root: %w", err)
		}
	}

	return nil
}

func withinResetRoot(path, root string) bool {
	if !filepath.IsAbs(path) || !filepath.IsAbs(root) {
		return false
	}

	relative, err := filepath.Rel(root, path)

	return err == nil && relative != "." && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func validateResetTarget(ctx context.Context, target resetTarget, cfg *config.Config) (err error) {
	defer func() {
		if err != nil {
			slog.Warn("daemon.hard_reset.target_rejected", "concern", "process.daemon.lifecycle")
		}
	}()
	if !withinResetRoot(target.Path, target.Root) {
		return fmt.Errorf("reset target %s is outside Clyde ownership", target.Path)
	}

	for current := filepath.Clean(
		target.Path,
	); withinResetRoot(current, target.Root); current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return fmt.Errorf("inspect reset target %s: %w", current, err)
		}

		if info.Mode()&os.ModeSymlink != 0 ||
			(current == filepath.Clean(target.Path) && info.IsDir() && !target.RemoveTree) {
			return fmt.Errorf("refuse symlink or directory reset target %s", current)
		}
	}

	resolvedTarget, err := resolvedResetPath(target.Path)
	if err != nil {
		return err
	}

	if err := validateResetCredentialPaths(target.Path, resolvedTarget, cfg); err != nil {
		return err
	}

	if target.AllowProtected {
		return nil
	}

	for _, path := range resetProtectedFiles(cfg) {
		if path == "" {
			continue
		}

		resolved, err := resolvedResetPath(homedir.Expand(path))
		if err != nil {
			return err
		}

		if resolved == resolvedTarget {
			return fmt.Errorf("reset target %s overlaps protected configuration data", target.Path)
		}
	}

	roots, err := resetProtectedDirectories(ctx, cfg)
	if err != nil {
		return err
	}

	for _, root := range roots {
		resolved, err := resolvedResetPath(root)
		if err != nil {
			return err
		}

		if withinResetRoot(resolvedTarget, resolved) || resolvedTarget == resolved {
			return fmt.Errorf("reset target %s overlaps protected directory %s", target.Path, root)
		}
	}

	return nil
}

func resetProtectedFiles(cfg *config.Config) []string {
	protected := []string{
		config.GlobalConfigPath(),
		cfg.MITM.CA.CertPath,
		cfg.MITM.CA.KeyPath,
		cfg.Export.AnthropicAPIKeyFile,
		cfg.Export.OpenAIAPIKeyFile,
		cfg.Adapter.Codex.AuthFile,
		cfg.Logging.Paths.CLI,
		cfg.Logging.Paths.Daemon,
		slogger.DefaultProcessPath(cfg.Logging, slogger.ProcessRoleCLI),
		slogger.DefaultProcessPath(cfg.Logging, slogger.ProcessRoleDaemon),
		os.Getenv("LOG_PATH"),
		adaptercodex.LogPath(),
		anthropic.LogPath(),
	}
	for _, model := range cfg.Adapter.Models {
		path := homedir.Expand(model.InstructionsFile)
		if path != "" && !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(config.GlobalConfigPath()), path)
		}

		protected = append(protected, path)
	}

	for _, spec := range config.LoggingSinkSpecs() {
		if override, ok := cfg.Logging.Sinks.Override(spec.Name); ok {
			protected = append(protected, override.Path)
		}
	}

	return protected
}

func validateResetCredentialPaths(target, resolvedTarget string, cfg *config.Config) error {
	if cfg == nil {
		return nil
	}

	paths, err := resetProtectedCredentialFiles(cfg)
	if err != nil {
		return err
	}

	for _, path := range paths {
		if path == "" {
			continue
		}

		resolved, err := resolvedResetPath(homedir.Expand(path))
		if err != nil {
			return err
		}

		if resolved == resolvedTarget ||
			withinResetRoot(resolved, resolvedTarget) ||
			withinResetRoot(resolvedTarget, resolved) {
			slog.Warn("daemon.hard_reset.credential_overlap", "concern", "process.daemon.lifecycle")

			return fmt.Errorf("%w: %s", errProtectedCredentialReset, target)
		}
	}

	return nil
}

func resetProtectedCredentialFiles(cfg *config.Config) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		wrapped := fmt.Errorf("resolve Antigravity credential home directory: %w", err)
		slog.Warn(
			"daemon.hard_reset.credential_home_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			wrapped,
		)

		return nil, wrapped
	}

	paths := []string{
		authprofile.RootDir(config.DefaultStateDir()),
		antigravityoauthcredentials.ManagedTokenPath(config.DefaultStateDir()),
		filepath.Join(home, antigravityoauthcredentials.CLITokenFile),
		filepath.Join(home, antigravityoauthcredentials.DesktopTokenFile),
		homedir.Expand(cfg.Adapter.Antigravity.CredentialsFile),
	}
	if path := cfg.Adapter.Antigravity.ClientIDFile; path != nil {
		paths = append(paths, *path)
	}

	if path := cfg.Adapter.Antigravity.ClientSecretFile; path != nil {
		paths = append(paths, *path)
	}

	return paths, nil
}

func resolvedResetPath(path string) (_ string, err error) {
	defer func() {
		if err != nil {
			slog.Warn(
				"daemon.hard_reset.path_resolution_failed",
				"concern",
				"process.daemon.lifecycle",
			)
		}
	}()
	path, err = filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve absolute reset path: %w", err)
	}

	var tail []string

	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			for _, part := range slices.Backward(tail) {
				resolved = filepath.Join(resolved, part)
			}

			return resolved, nil
		}

		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("resolve reset boundary %s: %w", path, err)
		}

		tail = append(tail, filepath.Base(path))
		parent := filepath.Dir(path)
		if parent == path {
			return "", fmt.Errorf("resolve filesystem reset root: %w", err)
		}

		path = parent
	}
}

func resetPlanPaths(
	ctx context.Context,
	targets []resetTarget,
	cfg *config.Config,
) ([]string, []string, error) {
	var removals, preserved []string
	removedTrees := make(map[string]bool)

	for _, target := range targets {
		path, err := resolvedResetPath(target.Path)
		if err != nil {
			return nil, nil, err
		}

		if _, found := removedTrees[path]; !found {
			removals = append(removals, path)
		}

		removedTrees[path] = removedTrees[path] || target.RemoveTree
	}

	if cfg == nil {
		return removals, preserved, nil
	}

	roots, err := resetProtectedDirectories(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}

	for _, root := range roots {
		path, err := resolvedResetPath(root)
		if err != nil {
			return nil, nil, err
		}

		if slices.Contains(preserved, path) {
			continue
		}

		overlaps := false

		for removed, removeTree := range removedTrees {
			if path == removed || (removeTree && withinResetRoot(path, removed)) ||
				withinResetRoot(removed, path) {
				overlaps = true
				break
			}
		}

		if !overlaps {
			preserved = append(preserved, path)
		}
	}

	return removals, preserved, nil
}

func resetProtectedDirectories(ctx context.Context, cfg *config.Config) (_ []string, err error) {
	defer func() {
		if err != nil {
			slog.WarnContext(
				ctx,
				"daemon.hard_reset.protected_roots_failed",
				"concern",
				"process.daemon.lifecycle",
			)
		}
	}()
	codex, err := codexstore.ResolveStorePathsFromEnv(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve protected Codex roots: %w", err)
	}

	cursor, err := cursorstore.ResolveDataRootsFromEnv(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve protected Cursor roots: %w", err)
	}

	zed, err := zedstore.ResolveDataRootsFromEnv(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve protected Zed roots: %w", err)
	}

	geminiRoots, err := geministore.ResolveProtectedRootsFromEnv(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve protected Gemini roots: %w", err)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve protected provider home: %w", err)
	}

	roots := []string{
		codex.CodexHome,
		codex.SQLiteHome,
		oauthcredentials.ResolveDirectory(home, ""),
		oauthcredentials.ResolveDirectory(home, os.Getenv("CLAUDE_CONFIG_DIR")),
		slogger.DefaultConcernRoot(cfg.Logging, slogger.ProcessRoleCLI),
		slogger.DefaultConcernRoot(cfg.Logging, slogger.ProcessRoleDaemon),
		filepath.Join(config.DefaultStateDir(), "exports"),
	}

	for _, root := range cursor {
		roots = append(roots, root.RootDir)
	}

	for _, root := range zed {
		roots = append(roots, root.RootDir)
	}

	roots = append(roots, geminiRoots...)

	return roots, nil
}
