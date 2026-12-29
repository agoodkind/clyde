package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/anthropic"
	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/daemonsupervisor"
	"goodkind.io/clyde/internal/mitm/capture"
	"goodkind.io/clyde/internal/testcli"
)

func resetTestRoots(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "clyde-reset-")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})

	for key, directory := range map[string]string{
		"HOME":                   "home",
		"XDG_CONFIG_HOME":        "config & custom",
		"XDG_STATE_HOME":         "state",
		"XDG_CACHE_HOME":         "cache",
		"XDG_RUNTIME_DIR":        "run",
		"CODEX_HOME":             "codex",
		"CLAUDE_CONFIG_DIR":      "claude",
		"CLYDE_CURSOR_DATA_DIRS": "cursor",
		"CLYDE_GEMINI_HOME":      "gemini",
		"CLYDE_ZED_DATA_DIRS":    "zed",
	} {
		t.Setenv(key, filepath.Join(root, directory))
	}

	for _, key := range []string{
		"LAUNCHD_LABEL",
		"LAUNCHD_DOMAIN",
		"LAUNCHD_PLIST",
		"SYSTEMD_UNIT",
		"SYSTEMD_USER_UNIT",
		"CLYDE_DAEMON_SUPERVISOR_SOCKET",
		"CLYDE_SLOG_PATH",
		"CLYDE_CODEX_LOG_PATH",
		"CLYDE_ANTHROPIC_LOG_PATH",
	} {
		t.Setenv(key, "")
	}

	return root
}

func writeResetFixture(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertResetProtectsPath(t *testing.T, path string) {
	t.Helper()
	protected := []byte("retained protected bytes")
	writeResetFixture(t, path, protected)
	configBody := []byte("[mitm.capture_store]\ndb_path = " + strconv.Quote(path) + "\n")
	writeResetFixture(t, config.GlobalConfigPath(), configBody)
	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		t.Fatal(err)
	}

	// Stop before the public operation if preflight is broken: RED must never
	// reach the machine's service manager.
	if _, err := hardResetTargetsForScope(t.Context(), cfg, HardResetScopeAll); err == nil {
		t.Fatalf("protected path accepted for deletion: %s", path)
	}

	var output bytes.Buffer
	if err := HardReset(t.Context(), &output); err == nil ||
		!strings.Contains(err.Error(), "protected") {
		t.Fatalf("expected protected-path refusal: %v", err)
	}

	if output.Len() != 0 {
		t.Fatalf("service removal ran before refusal: %s", &output)
	}

	for _, file := range []struct {
		path string
		body []byte
	}{
		{path, protected},
		{config.GlobalConfigPath(), configBody},
	} {
		got, err := os.ReadFile(file.path)
		if err != nil || !bytes.Equal(got, file.body) {
			t.Fatalf("protected bytes changed at %s: %v", file.path, err)
		}
	}
}

func TestHardResetProtectsResolvedSidecarLogs(t *testing.T) {
	resetTestRoots(t)

	for _, sidecar := range []struct {
		name, override string
		path           func() string
	}{
		{"codex", "CLYDE_CODEX_LOG_PATH", adaptercodex.LogPath},
		{"anthropic", "CLYDE_ANTHROPIC_LOG_PATH", anthropic.LogPath},
	} {
		t.Run(
			sidecar.name+"/default",
			func(t *testing.T) { assertResetProtectsPath(t, sidecar.path()) },
		)
		t.Run(
			sidecar.name+"/override",
			func(t *testing.T) {
				t.Setenv(
					sidecar.override,
					filepath.Join(config.DefaultStateDir(), sidecar.name+"-custom.jsonl"),
				)
				assertResetProtectsPath(t, sidecar.path())
			},
		)
	}
}

func TestHardResetProtectsConfiguredClaudeRoot(t *testing.T) {
	resetTestRoots(t)
	t.Setenv("HOME", config.DefaultStateDir())

	for _, scenario := range []struct{ name, configured, directory string }{
		{"default", "", filepath.Join(os.Getenv("HOME"), ".claude")},
		{
			"custom",
			filepath.Join(config.DefaultStateDir(), "claude-custom"),
			filepath.Join(config.DefaultStateDir(), "claude-custom"),
		},
		{"expanded", "~/claude-expanded", filepath.Join(os.Getenv("HOME"), "claude-expanded")},
	} {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				t.Setenv("CLAUDE_CONFIG_DIR", scenario.configured)
				assertResetProtectsPath(t, filepath.Join(scenario.directory, ".credentials.json"))
			},
		)
	}
}

func TestHardResetProtectsConfiguredAntigravityCredentialFile(t *testing.T) {
	resetTestRoots(t)
	state := config.DefaultStateDir()
	credentialPath := filepath.Join(state, "hooks", "antigravity-token.json")
	cfg := &config.Config{
		Adapter: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{CredentialsFile: credentialPath},
		},
	}
	target := resetLogTarget(filepath.Dir(credentialPath), state, true)
	if err := validateResetTarget(t.Context(), target, cfg); err == nil ||
		!strings.Contains(err.Error(), "protected") {
		t.Fatalf("validateResetTarget error = %v, want protected credential path rejection", err)
	}
}

func TestHardResetProtectsManagedAntigravityTokenFile(t *testing.T) {
	resetTestRoots(t)
	state := config.DefaultStateDir()
	managedPath := filepath.Join(state, "antigravity", "oauth-token.json")
	cfg := config.NewConfigWithDefaults()
	target := resetLogTarget(filepath.Dir(managedPath), state, true)
	if err := validateResetTarget(t.Context(), target, cfg); err == nil ||
		!strings.Contains(err.Error(), "protected") {
		t.Fatalf("validateResetTarget error = %v, want protected managed token rejection", err)
	}
}

func TestHardResetProtectsAuthProfileStoreRoot(t *testing.T) {
	resetTestRoots(t)
	state := config.DefaultStateDir()
	profileDir := filepath.Join(state, "auth", "antigravity", "profiles")
	cfg := config.NewConfigWithDefaults()
	target := resetLogTarget(profileDir, state, true)
	if err := validateResetTarget(t.Context(), target, cfg); err == nil ||
		!strings.Contains(err.Error(), "protected") {
		t.Fatalf("validateResetTarget error = %v, want protected auth profile rejection", err)
	}
}

func TestHardResetRejectsProtectedTargetsBeforeServiceRemoval(t *testing.T) {
	root := resetTestRoots(t)

	for _, kind := range []string{
		"outside",
		"ca",
		"config",
		"credentials",
		"log",
		"directory",
		"symlink",
		"parent_symlink",
	} {
		t.Run(
			kind,
			func(t *testing.T) {
				path := filepath.Join(config.DefaultStateDir(), "capture.db")
				extra := ""
				switch kind {
				case "outside":
					path = filepath.Join(root, "sibling", "database.db")
				case "ca":
					extra = "\n[mitm.ca]\nkey_path = " + strconv.Quote(path) + "\n"
				case "config":
					path = config.GlobalConfigPath()
				case "credentials":
					extra = "\n[export]\nopenai_api_key_file = " + strconv.Quote(path) + "\n"
				case "log":
					extra = "\n[logging.paths]\ndaemon = " + strconv.Quote(path) + "\n"
				case "directory":
					path = filepath.Join(config.DefaultStateDir(), "directory")
					if err := os.MkdirAll(path, 0o700); err != nil {
						t.Fatal(err)
					}
				case "symlink", "parent_symlink":
					sentinel := filepath.Join(root, kind, "provider.db")
					writeResetFixture(t, sentinel, []byte("protected provider bytes"))
					link := filepath.Join(config.DefaultStateDir(), kind)
					if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
						t.Fatal(err)
					}

					target := sentinel
					path = link
					if kind == "parent_symlink" {
						target = filepath.Dir(sentinel)
						path = filepath.Join(link, "provider.db")
					}

					if err := os.Symlink(target, link); err != nil {
						t.Fatal(err)
					}
				}

				body := []byte(
					"[mitm.capture_store]\ndb_path = " + strconv.Quote(path) + "\n" + extra,
				)
				writeResetFixture(t, config.GlobalConfigPath(), body)
				var output bytes.Buffer
				if err := HardReset(t.Context(), &output); err == nil {
					t.Fatal("protected target was accepted")
				}

				if output.Len() != 0 {
					t.Fatalf("service removal ran before rejection: %s", &output)
				}

				preserved, err := os.ReadFile(config.GlobalConfigPath())
				if err != nil || !bytes.Equal(body, preserved) {
					t.Fatalf("config changed: %v", err)
				}
			},
		)
	}
}

func TestHardResetInventoryPreservesConfigWithSharedRoots(t *testing.T) {
	resetTestRoots(t)
	t.Setenv("XDG_CONFIG_HOME", os.Getenv("XDG_STATE_HOME"))
	t.Setenv("XDG_CACHE_HOME", os.Getenv("XDG_STATE_HOME"))
	body := []byte("# shared parent, preserved bytes\n")
	writeResetFixture(t, config.GlobalConfigPath(), body)
	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		t.Fatal(err)
	}

	targets, err := hardResetTargetsForScope(t.Context(), cfg, HardResetScopeAll)
	if err != nil {
		t.Fatal(err)
	}

	for _, target := range targets {
		if target.Path == config.GlobalConfigPath() {
			t.Fatal("config joined deletion inventory")
		}
	}

	got, err := os.ReadFile(config.GlobalConfigPath())
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("shared-root config changed: %v", err)
	}
}

func TestHardResetScopesSelectOnlyTheirOwnedTargets(t *testing.T) {
	resetTestRoots(t)
	writeResetFixture(t, config.GlobalConfigPath(), []byte("# test\n"))
	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		t.Fatal(err)
	}

	for _, scope := range []HardResetScope{
		HardResetScopeDB,
		HardResetScopeState,
		HardResetScopeCache,
		HardResetScopeConfig,
		HardResetScopeHooks,
	} {
		targets, err := hardResetTargetsForScope(t.Context(), cfg, scope)
		if err != nil || len(targets) == 0 {
			t.Fatalf("scope %q targets = %v, %v", scope, targets, err)
		}

		for _, target := range targets {
			if scope == HardResetScopeConfig && !target.RemoveTree {
				t.Fatalf("config target = %+v, want a directory removal", target)
			}

			if scope == HardResetScopeHooks &&
				target.Path != filepath.Join(config.DefaultStateDir(), "hooks") {
				t.Fatalf("hooks target = %+v", target)
			}
		}
	}
}

func TestHardResetDefaultInventoryIncludesHooksLogsAndLocks(t *testing.T) {
	resetTestRoots(t)
	writeResetFixture(t, config.GlobalConfigPath(), []byte("# test\n"))
	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		t.Fatal(err)
	}

	targets, err := hardResetTargetsForScope(t.Context(), cfg, HardResetScopeAll)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		filepath.Join(config.DefaultStateDir(), "hooks"),
		filepath.Join(config.DefaultStateDir(), "clyde-cli.jsonl.lock"),
		filepath.Join(config.DefaultStateDir(), "clyde-daemon.jsonl.lock"),
		filepath.Join(config.DefaultStateDir(), "update.lock"),
		capture.StatePath(cfg.MITM.CaptureDir),
		capture.StatePath(cfg.MITM.CaptureDir) + "-wal",
		capture.StatePath(cfg.MITM.CaptureDir) + "-shm",
		capture.SegmentDirectory(cfg.MITM.CaptureDir),
		filepath.Join(config.GlobalCacheDir(), "conversation-index.db"),
		filepath.Join(config.GlobalCacheDir(), "conversation-index.db-wal"),
		filepath.Join(config.GlobalCacheDir(), "conversation-index.json"),
		filepath.Join(config.GlobalCacheDir(), "cursor-composer-stocks.json"),
	}
	history := filepath.Dir(conversation.RetainedPath())

	for _, target := range targets {
		if target.Path == history || filepath.Dir(target.Path) == history {
			t.Fatalf("reset deletes the conversation history: %s", target.Path)
		}
	}

	for _, path := range want {
		found := false

		for _, target := range targets {
			if target.Path == path {
				found = true
				break
			}
		}

		if !found {
			t.Fatalf("default reset target list lacks %s", path)
		}
	}
}

func TestHardResetConfigScopeDoesNotRequireParsedConfig(t *testing.T) {
	resetTestRoots(t)
	writeResetFixture(t, config.GlobalConfigPath(), []byte("invalid = ["))
	targets, err := hardResetTargetsForScope(t.Context(), nil, HardResetScopeConfig)
	if err != nil {
		t.Fatal(err)
	}

	if len(targets) != 1 || targets[0].Path != filepath.Dir(config.GlobalConfigPath()) {
		t.Fatalf("config targets = %+v", targets)
	}
}

func TestHardResetRejectsRootResolvingIntoProviderData(t *testing.T) {
	resetTestRoots(t)
	provider := os.Getenv("CODEX_HOME")
	if err := os.MkdirAll(provider, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(os.Getenv("XDG_STATE_HOME"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(provider, config.DefaultStateDir()); err != nil {
		t.Fatal(err)
	}

	writeResetFixture(t, config.GlobalConfigPath(), []byte("# preserve provider root\n"))
	var output bytes.Buffer
	if err := HardReset(t.Context(), &output); err == nil {
		t.Fatal("provider-backed Clyde root was accepted")
	}

	if output.Len() != 0 {
		t.Fatalf("service removal occurred: %s", &output)
	}
}

func TestHardResetCommandRequiresApply(t *testing.T) {
	binary := testcli.Binary(t)
	resetTestRoots(t)
	const original = "keep the original cache"
	writeResetFixture(t, conversation.CachePath(), []byte(original))

	command := exec.CommandContext(t.Context(), binary, "daemon", "hard-reset")
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 ||
		!strings.Contains(string(output), "daemon hard-reset requires --apply") {
		t.Fatalf("hard reset without --apply: %v\n%s", err, output)
	}

	body, err := os.ReadFile(conversation.CachePath())
	if err != nil || string(body) != original {
		t.Fatalf("hard reset without --apply changed the cache: %v", err)
	}
}

func TestHardResetUsesNativeInstallerAndPreservesProtectedFiles(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native service platforms only")
	}

	cliBinary := testcli.Binary(t)
	managerBinary := testcli.ResetServiceManager(t)

	root := resetTestRoots(t)
	bin := filepath.Join(root, "clyde")
	body, err := os.ReadFile(managerBinary)
	if err != nil {
		t.Fatal(err)
	}

	writeResetFixture(t, bin, body)
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}

	managerDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(managerDir, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"launchctl", "systemctl"} {
		if err := os.Symlink(managerBinary, filepath.Join(managerDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", managerDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CLYDE_RESET_TEST_ROOT", root)
	t.Setenv("INSTALL_BIN", filepath.Join(root, "stale-must-not-run"))
	t.Setenv("LOG_PATH", filepath.Join(root, "native.log"))
	configBody := []byte(
		"# Preserve these exact bytes.\n[logging.cleanup]\nenabled = false\n[conversation.semantic]\ningestion_enabled = false\nsearch_enabled = false\n[adapter]\nenabled = false\n[mitm]\nenabled_default = false\n[mitm.capture_store]\ndb_path = " + strconv.Quote(
			filepath.Join(config.DefaultStateDir(), "custom", "capture.db"),
		) + "\n",
	)
	writeResetFixture(t, config.GlobalConfigPath(), configBody)
	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		t.Fatal(err)
	}

	oldSupervisor := startResetFixtureDaemon(t, bin)
	oldWorkerIDs, err := childProcessIDs(t.Context(), oldSupervisor)
	if err != nil || len(oldWorkerIDs) == 0 {
		t.Fatalf("identify old workers: %v, %v", oldWorkerIDs, err)
	}

	oldProcesses := make([]resetProcess, 0, len(oldWorkerIDs)+1)
	for _, pid := range append(oldWorkerIDs, oldSupervisor) {
		process, err := readResetProcess(t.Context(), pid)
		if err != nil {
			t.Fatalf("read old process %d: %v", pid, err)
		}

		oldProcesses = append(oldProcesses, process)
	}

	writeResetFixture(t, filepath.Join(root, "new-pid"), []byte(strconv.Itoa(oldSupervisor)))
	rotatedLog := filepath.Join(config.DefaultStateDir(), "clyde-daemon-old.jsonl.gz")
	writeResetFixture(t, rotatedLog, []byte("old incompatible store bytes"))

	targets, err := hardResetTargetsForScope(t.Context(), cfg, HardResetScopeAll)
	if err != nil {
		t.Fatal(err)
	}

	var inventory []string

	for _, target := range targets {
		if target.Path == config.DaemonSocketPath() ||
			target.Path == daemonsupervisor.SocketPath(config.RuntimeDir()) {
			continue
		}

		path := target.Path
		if target.RemoveTree {
			path = filepath.Join(path, "old-sentinel.jsonl")
		}

		writeResetFixture(t, path, []byte("old incompatible store bytes"))
		inventory = append(inventory, path)
	}

	writeResetFixture(t, filepath.Join(root, "inventory"), []byte(strings.Join(inventory, "\n")))

	protected := []string{
		config.GlobalConfigPath(),
		cfg.MITM.CA.CertPath,
		cfg.MITM.CA.KeyPath,
		filepath.Join(config.DefaultStateDir(), "exports", "transcript.md"),
		filepath.Join(config.DefaultStateDir(), "sibling.db"),
		filepath.Join(os.Getenv("CODEX_HOME"), "auth.json"),
		filepath.Join(os.Getenv("CODEX_HOME"), "state_5.sqlite"),
		filepath.Join(os.Getenv("CLYDE_CURSOR_DATA_DIRS"), "User", "globalStorage", "state.vscdb"),
		filepath.Join(root, "lm-semantic-search", "collection.db"),
		filepath.Join(root, "sibling-repo", "database.db"),
	}
	for _, path := range protected {
		if path != config.GlobalConfigPath() {
			writeResetFixture(t, path, []byte("protected sentinel: "+path))
		}
	}

	before := make(map[string][]byte)

	for _, path := range protected {
		before[path], err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
	}

	store, err := capture.Open(
		t.Context(),
		capture.Config{Dir: cfg.MITM.CaptureDir},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("open read handles: %v", err)
	}

	writerErr := store.StartWriter(t.Context())
	_ = store.Close(t.Context(), "reset test")

	if writerErr == nil {
		t.Fatal("old fixture database unexpectedly decoded")
	}

	// SQLite can remove malformed sidecars during its failed open. Restore the
	// complete old-file inventory before testing the reset boundary.
	for _, path := range inventory {
		writeResetFixture(t, path, []byte("old incompatible store bytes"))
	}

	var successor resetProcess
	t.Cleanup(func() {
		var processes []resetProcess
		if t.Failed() {
			var err error
			processes, err = hardResetProcesses(context.Background(), bin)
			if err != nil {
				t.Error(err)
				return
			}
		} else {
			processes = []resetProcess{successor}
		}

		if err := stopResetProcesses(context.Background(), processes); err != nil {
			t.Error(err)
		}
	})
	replaceResetFixtureExecutable(t, bin, cliBinary)

	for _, process := range oldProcesses {
		alive, err := sameResetProcess(t.Context(), process)
		if err != nil || !alive {
			t.Fatalf("old process %d did not survive executable replacement: %v", process.PID, err)
		}
	}

	t.Setenv("CLYDE_RESET_TEST_LATE_WORKER", "1")
	var outputBuffer bytes.Buffer
	operations := nativeResetOperations()
	operations.executable = func() (string, error) { return bin, nil }
	operations.processes = func(ctx context.Context, executable string) ([]resetProcess, error) {
		return hardResetProcessesWithChildren(
			ctx,
			executable,
			func(ctx context.Context, pid int) ([]int, error) {
				return resetFixtureChildren(ctx, root, pid)
			},
		)
	}
	err = hardResetWithOperations(
		t.Context(),
		&outputBuffer,
		HardResetOptions{Scope: HardResetScopeAll},
		operations,
	)
	output := outputBuffer.Bytes()
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(root, "new-daemon.log"))
		t.Fatalf("hard reset: %v\n%s\nnew daemon:\n%s", err, output, log)
	}

	if !strings.Contains(string(output), "installation and status check succeeded") {
		t.Fatalf("missing installed status: %s", output)
	}

	removalPaths := resetPlanSection(t, output, "Clyde hard reset removal targets:")
	preservedPaths := resetPlanSection(t, output, "Clyde hard reset preserved roots:")

	for _, path := range []string{
		filepath.Join(config.DefaultStateDir(), "logs"),
		filepath.Join(config.DefaultStateDir(), "clyde-cli.jsonl"),
		filepath.Join(config.DefaultStateDir(), "clyde-daemon.jsonl"),
		rotatedLog,
	} {
		resolved, err := resolvedResetPath(path)
		if err != nil {
			t.Fatal(err)
		}

		if !removalPaths[resolved] || preservedPaths[resolved] {
			t.Errorf("log path must appear only in removal targets: %s", resolved)
		}
	}

	for path := range preservedPaths {
		for removed := range removalPaths {
			if path == removed || withinResetRoot(path, removed) || withinResetRoot(removed, path) {
				t.Errorf("preserved root %s overlaps removal target %s", path, removed)
			}
		}
	}

	for _, marker := range []string{
		"Clyde hard reset removal targets:",
		"Clyde hard reset preserved roots:",
		filepath.Join(config.DefaultStateDir(), "hooks"),
		filepath.Join(config.DefaultStateDir(), "clyde-cli.jsonl.lock"),
		filepath.Join(config.DefaultStateDir(), "clyde-daemon.jsonl.lock"),
		filepath.Join(config.DefaultStateDir(), "update.lock"),
	} {
		if !strings.Contains(string(output), marker) {
			t.Fatalf("hard reset output missing %q: %s", marker, output)
		}
	}

	for _, path := range inventory {
		body, err := os.ReadFile(path)
		if err == nil && bytes.Contains(body, []byte("old incompatible store bytes")) {
			t.Fatalf("old data survived: %s", path)
		}
	}

	for path, want := range before {
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("protected bytes changed: %s: %v", path, err)
		}
	}

	store, err = capture.Open(
		t.Context(),
		capture.Config{Dir: cfg.MITM.CaptureDir},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("fresh store creation: %v", err)
	}

	if err := store.StartWriter(t.Context()); err != nil {
		t.Fatalf("fresh store writer start: %v", err)
	}

	if err := store.Close(t.Context(), "reset test"); err != nil {
		t.Fatal(err)
	}

	status := InspectStatus(t.Context())
	if !status.SupervisorResponding || !status.DaemonResponding ||
		status.SupervisorPID == oldSupervisor {
		t.Fatalf("replacement executable did not start a new daemon: %+v", status)
	}

	successor, err = readResetProcess(t.Context(), status.SupervisorPID)
	if err != nil {
		t.Fatalf("read replacement supervisor: %v", err)
	}

	commands, err := os.ReadFile(filepath.Join(root, "commands"))
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(commands), "lm-semantic-search") ||
		strings.Contains(string(commands), "hooks") {
		t.Fatalf("reset exceeded service scope: %s", commands)
	}

	if _, err := os.Stat(conversation.CachePath()); err != nil {
		t.Fatalf("reset did not populate the conversation cache: %v", err)
	}

	for _, process := range oldProcesses {
		alive, err := sameResetProcess(t.Context(), process)
		if err != nil || alive {
			t.Fatalf("old inode process %d survived reset: %v", process.PID, err)
		}
	}

	latePIDBytes, err := os.ReadFile(filepath.Join(root, "late-pid"))
	if err != nil {
		t.Fatal(err)
	}

	latePID, err := strconv.Atoi(string(latePIDBytes))
	if err != nil {
		t.Fatal(err)
	}

	if process, err := readResetProcess(t.Context(), latePID); err == nil {
		t.Fatalf("worker spawned during teardown survived: %d", process.PID)
	}
}

// resetFixtureChildren checks real parentage for fixture processes and avoids
// reading executable and environment details for unrelated processes.
func resetFixtureChildren(ctx context.Context, root string, parentPID int) ([]int, error) {
	children, err := childProcessIDs(ctx, parentPID)
	if err != nil || parentPID != 1 {
		return children, err
	}

	body, err := os.ReadFile(filepath.Join(root, "late-pid"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read late fixture worker PID: %w", err)
	}

	worker, err := strconv.Atoi(string(body))
	if err != nil {
		return nil, fmt.Errorf("parse late fixture worker PID: %w", err)
	}

	if !slices.Contains(children, worker) {
		return nil, fmt.Errorf("late fixture worker %d did not reparent to PID 1", worker)
	}

	return []int{worker}, nil
}

func startResetFixtureDaemon(t *testing.T, bin string) int {
	t.Helper()
	logFile, err := os.Create(filepath.Join(filepath.Dir(bin), "old-daemon.log"))
	if err != nil {
		t.Fatal(err)
	}

	command := exec.Command(bin, "daemon", "run")
	command.Stdout, command.Stderr = logFile, logFile
	if err := command.Start(); err != nil {
		_ = logFile.Close()
		t.Fatal(err)
	}

	_ = logFile.Close()
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	t.Cleanup(func() {
		if err := command.Process.Signal(os.Interrupt); err != nil &&
			!errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = command.Process.Kill()
			t.Error("old daemon did not exit")
		}
	})
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	retry := time.NewTicker(10 * time.Millisecond)
	defer retry.Stop()

	for {
		socket := daemonsupervisor.SocketPath(config.RuntimeDir())
		if socketExists(socket) {
			status, err := daemonsupervisor.RequestStatus(t.Context(), socket)
			if err == nil && status.PID == command.Process.Pid {
				return status.PID
			}
		}

		select {
		case err := <-done:
			done <- err
			t.Fatalf("old daemon exited before it was ready: %v", err)
		case <-deadline.C:
			t.Fatal("old daemon did not become ready")
		case <-retry.C:
		}
	}
}

func TestHardResetReportsInstallFailureAndAllowsRetry(t *testing.T) {
	resetTestRoots(t)
	configBody := []byte(
		"# Preserve these exact bytes.\n[conversation.semantic]\ningestion_enabled = false\nsearch_enabled = false\n",
	)
	writeResetFixture(t, config.GlobalConfigPath(), configBody)
	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		t.Fatal(err)
	}

	storePath := cfg.MITM.CaptureStore.DBPath
	writeResetFixture(t, storePath, []byte("old state"))
	installFailure := errors.New("test installer refused the service")
	var output bytes.Buffer
	registered := true
	removed := false
	operations := resetOperations{
		executable: os.Executable,
		processes:  func(context.Context, string) ([]resetProcess, error) { return nil, nil },
		remove: func(context.Context, func(string) (string, bool), io.Writer) error {
			if registered {
				if _, err := os.Stat(storePath); err != nil {
					t.Fatalf("reset removed data before unregistering the service: %v", err)
				}
			}

			registered = false
			removed = true

			return nil
		},
		install: func(context.Context, func(string) (string, bool), io.Writer) error {
			if !removed || registered {
				t.Fatal("reset installed the service before unregistering the previous service")
			}

			if _, err := os.Stat(storePath); !os.IsNotExist(err) {
				t.Fatalf("old data survived until installation: %v", err)
			}

			return installFailure
		},
	}
	options := HardResetOptions{Scope: HardResetScopeAll}
	err = hardResetWithOperations(t.Context(), &output, options, operations)
	if !errors.Is(err, installFailure) ||
		!strings.Contains(err.Error(), "clyde data reset; native installation failed") {
		t.Fatalf("installation failure was not reported: %v\n%s", err, &output)
	}

	if strings.Contains(output.String(), "installation and status check succeeded") {
		t.Fatal("failed install claimed success")
	}

	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Fatalf("data survived failed installation: %v", err)
	}

	installFailure = nil
	removed = false
	output.Reset()
	if err := hardResetWithOperations(t.Context(), &output, options, operations); err != nil {
		t.Fatalf("rerun with absent data and service: %v\n%s", err, &output)
	}

	if !strings.Contains(output.String(), "installation and status check succeeded") {
		t.Fatalf("missing successful reset output: %s", &output)
	}

	got, err := os.ReadFile(config.GlobalConfigPath())
	if err != nil || !bytes.Equal(got, configBody) {
		t.Fatalf("rerun changed protected configuration: %v", err)
	}
}

func TestHardResetPlanFiltersOverlappingRoots(t *testing.T) {
	root := resetTestRoots(t)
	provider := os.Getenv("CODEX_HOME")
	writeResetFixture(t, filepath.Join(provider, "auth.json"), []byte("protected bytes"))
	alias := filepath.Join(root, "provider-alias")
	if err := os.Symlink(provider, alias); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		t.Fatal(err)
	}

	resolvedProvider, err := filepath.EvalSymlinks(provider)
	if err != nil {
		t.Fatal(err)
	}

	for _, scenario := range []struct {
		name, path string
		removeTree bool
		preserved  bool
	}{
		{"equal", alias, true, false},
		{"removed ancestor", root, true, false},
		{"removed content", filepath.Join(alias, "auth.json"), false, false},
		{"sibling", provider + "-sibling", true, true},
	} {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				target := resetTarget{Path: scenario.path, RemoveTree: scenario.removeTree}
				canonical := target
				canonical.Path, err = resolvedResetPath(target.Path)
				if err != nil {
					t.Fatal(err)
				}

				var output bytes.Buffer
				if err := printResetPlan(
					t.Context(),
					&output,
					[]resetTarget{target, canonical},
					cfg,
				); err != nil {
					t.Fatal(err)
				}

				removed := resetPlanSection(t, output.Bytes(), "Clyde hard reset removal targets:")
				preserved := resetPlanSection(
					t,
					output.Bytes(),
					"Clyde hard reset preserved roots:",
				)
				if len(removed) != 1 || preserved[resolvedProvider] != scenario.preserved {
					t.Fatalf("unexpected reset plan: %s", &output)
				}
			},
		)
	}
}

func resetPlanSection(t *testing.T, output []byte, heading string) map[string]bool {
	t.Helper()
	_, section, found := strings.Cut(string(output), heading+"\n")
	if !found {
		t.Fatalf("missing reset plan section %q: %s", heading, output)
	}

	paths := make(map[string]bool)

	for _, line := range strings.Split(section, "\n") {
		path, ok := strings.CutPrefix(line, "  ")
		if !ok {
			break
		}

		resolved, err := resolvedResetPath(path)
		if err != nil {
			t.Fatal(err)
		}

		if path != resolved {
			t.Errorf("reset plan path %s is not canonical: want %s", path, resolved)
		}

		if paths[resolved] {
			t.Errorf("duplicate reset plan path in %s: %s", heading, resolved)
		}

		paths[resolved] = true
	}

	return paths
}

func replaceResetFixtureExecutable(t *testing.T, path string, replacementFixture string) {
	t.Helper()
	previous, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	replacement := path + ".updated"
	if err := os.Link(replacementFixture, replacement); err != nil {
		if !errors.Is(err, syscall.EXDEV) {
			t.Fatal(err)
		}

		body, err := os.ReadFile(replacementFixture)
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(replacement, body, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}

	current, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if os.SameFile(previous, current) {
		t.Fatal("installed executable inode did not change")
	}
}

func TestResetProcessIdentityRejectsSiblingRootsAndCommands(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}

	socket := "/tmp/reset-fixture/daemon.supervisor.sock"
	process := resetProcess{
		Executable:       executable,
		Arguments:        []string{executable, "daemon", "worker"},
		SupervisorSocket: socket,
	}
	if !resetProcessMatches(process, executable, socket, false) {
		t.Fatal("owned worker rejected")
	}

	if resetProcessMatches(process, executable, socket+"-sibling", false) {
		t.Fatal("sibling runtime accepted")
	}

	process.Arguments = []string{executable, "daemon", "hard-reset"}
	if resetProcessMatches(process, executable, socket, false) {
		t.Fatal("operator process accepted as worker")
	}

	process.Arguments = []string{executable, "daemon", "run"}
	if !resetProcessMatches(process, executable, socket, true) {
		t.Fatal("identified supervisor rejected")
	}

	if resetProcessMatches(process, executable+"-other", socket, true) {
		t.Fatal("different executable accepted")
	}
}

func TestResetReadsCurrentProcessIdentity(t *testing.T) {
	process, err := readResetProcess(t.Context(), os.Getpid())
	if err != nil {
		t.Fatal(err)
	}

	if process.PID != os.Getpid() || process.Executable == "" || process.Started == "" {
		t.Fatalf("incomplete process identity: %+v", process)
	}

	alive, err := sameResetProcess(t.Context(), process)
	if err != nil || !alive {
		t.Fatalf("current process identity did not match: %v", err)
	}

	process.Started = "different start stamp"
	alive, err = sameResetProcess(t.Context(), process)
	if err != nil || alive {
		t.Fatalf("reused PID accepted: %v", err)
	}
}

func TestResetStopsOnlyTheIdentifiedFixtureProcess(t *testing.T) {
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	process, err := readResetProcess(t.Context(), child.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}

	if err := stopResetProcesses(t.Context(), []resetProcess{process}); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Kill(os.Getpid(), 0); err != nil {
		t.Fatalf("test process affected: %v", err)
	}
}
