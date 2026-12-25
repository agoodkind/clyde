// Package deploy owns Clyde's daemon deploy decision tree.
package deploy

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type runtimeOS string

const (
	runtimeOSDarwin runtimeOS = "darwin"
	runtimeOSLinux  runtimeOS = "linux"
)

type platform string

const (
	platformDarwin platform = "Darwin"
	platformLinux  platform = "Linux"
)

type action string

const (
	actionUnset          action = ""
	actionInstallService action = "install_service"
	actionRestartService action = "restart_service"
	actionReloadDaemon   action = "reload_daemon"
	actionRefuse         action = "refuse"
)

type reason string

const (
	reasonChangedServiceConfig reason = "changed_service_config"
	reasonDeployRequired       reason = "deploy_required"
	reasonMissingService       reason = "missing_service"
	reasonInactiveService      reason = "inactive_service"
	reasonUnhealthyService     reason = "unhealthy_service"
	reasonStaleRootParent      reason = "stale_root_parent"
	reasonWorkerReload         reason = "worker_reload"
)

type cause string

const (
	causeUnset                    cause = ""
	causeConfigMismatchOrMissing  cause = "config_mismatch_or_missing"
	causeLaunchdNotLoaded         cause = "launchctl_not_loaded"
	causeLaunchdSpawnFailed       cause = "launchd_spawn_failed"
	causeSystemdInactive          cause = "systemd_inactive"
	causeRunningFingerprintFailed cause = "running_fingerprint_failed"
	causeRunningFingerprintEmpty  cause = "running_fingerprint_empty"
	causeFingerprintMismatch      cause = "fingerprint_mismatch"
)

type config struct {
	Platform        platform
	ReloadOnly      bool
	Home            string
	InstallBin      string
	LogPath         string
	LaunchdLabel    string
	LaunchdPlist    string
	LaunchdDomain   string
	SystemdUnit     string
	SystemdUserUnit string
	Environment     []field
}

type field struct {
	Key   string
	Value string
}

type logger struct {
	writer io.Writer
}

type fileSystem interface {
	readFile(path string) ([]byte, error)
	writeFile(path string, body []byte, perm os.FileMode) error
	mkdirAll(path string, perm os.FileMode) error
	pathExists(path string) (bool, error)
	remove(path string) error
}

type runner interface {
	run(ctx context.Context, command command) commandResult
}

type dependencies struct {
	fileSystem          fileSystem
	runner              runner
	logWriter           io.Writer
	stdout              io.Writer
	stderr              io.Writer
	compiledFingerprint func() string
	runningFingerprint  func(ctx context.Context) (string, error)
	readinessProbe      ReadinessProbe
	readinessTimeout    time.Duration
	readinessInterval   time.Duration
	now                 func() time.Time
	wait                func(ctx context.Context, delay time.Duration) error
}

// Fingerprints supplies the supervisor fingerprints the deploy compares to
// choose between a hot reload and a full restart. Compiled returns the running
// deploy process's own build-stamped fingerprint, which is the freshly
// installed binary because make deploy runs the installed binary's deploy
// command. Running RPCs the live daemon. Passing them as typed calls keeps the
// deploy from scraping a subprocess's console for the values.
type Fingerprints struct {
	Compiled  func() string
	Running   func(ctx context.Context) (string, error)
	Readiness ReadinessProbe
}

type outcome struct {
	action action
	reason reason
	cause  cause
}

type command struct {
	name string
	args []string
}

type commandResult struct {
	output   string
	exitCode int
	err      error
}

type executor struct {
	config              config
	files               fileSystem
	runner              runner
	logger              logger
	stdout              io.Writer
	stderr              io.Writer
	outcome             outcome
	compiledFingerprint func() string
	runningFingerprint  func(ctx context.Context) (string, error)
	readinessProbe      ReadinessProbe
	readinessTimeout    time.Duration
	readinessInterval   time.Duration
	now                 func() time.Time
	wait                func(ctx context.Context, delay time.Duration) error
}

const (
	defaultLaunchdLabel = "io.goodkind.clyde.daemon"
	defaultSystemdUnit  = "clyde-daemon.service"
)

const (
	fieldKeyReason           = "reason"
	fieldKeyCause            = "cause"
	fieldKeyErr              = "err"
	fieldKeyStep             = "step"
	fieldKeyStatus           = "status"
	fieldKeyCommand          = "command"
	fieldKeyOutput           = "output"
	fieldKeyLabel            = "label"
	fieldKeyPlist            = "plist"
	fieldKeyTarget           = "target"
	fieldKeyUnit             = "unit"
	systemctlStatusArgument  = "status"
	systemctlNoPagerFlag     = "--no-pager"
	systemctlCommand         = "systemctl"
	systemctlUserFlag        = "--user"
	launchctlCommand         = "launchctl"
	launchctlBootoutArgument = "bootout"
	launchctlPrintArgument   = "print"
)

//go:embed templates/macos.plist.in
var darwinTemplate string

//go:embed templates/systemd.service.in
var linuxTemplate string

// RunFromEnv loads deploy config from the current runtime and environment, then
// executes the daemon deploy decision tree.
func RunFromEnv(
	ctx context.Context,
	lookup func(string) (string, bool),
	reloadOnly bool,
	stdout io.Writer,
	stderr io.Writer,
	fingerprints Fingerprints,
) error {
	logWriter := stderr
	if logWriter == nil {
		logWriter = io.Discard
	}

	targetPlatform, err := detectPlatform()
	if err != nil {
		slog.WarnContext(ctx, "deploy.detect_platform_failed", "err", err)
		return fmt.Errorf("detect platform: %w", err)
	}

	log := newLogger(logWriter)
	cfg, err := loadConfigFromEnv(targetPlatform, lookup)
	if err != nil {
		log.event("config.load_failed", field{Key: fieldKeyErr, Value: err.Error()})
		slog.WarnContext(ctx, "deploy.load_config_failed", "err", err)

		return fmt.Errorf("load deploy config: %w", err)
	}

	cfg.ReloadOnly = reloadOnly

	return run(
		ctx,
		cfg,
		dependencies{
			fileSystem:          osFileSystem{},
			runner:              execRunner{},
			logWriter:           logWriter,
			stdout:              stdout,
			stderr:              stderr,
			compiledFingerprint: fingerprints.Compiled,
			runningFingerprint:  fingerprints.Running,
			readinessProbe:      fingerprints.Readiness,
			readinessTimeout:    defaultReadinessTimeout,
			readinessInterval:   defaultReadinessInterval,
			now:                 time.Now,
			wait:                waitWithContext,
		},
	)
}

func detectPlatform() (platform, error) {
	switch runtimeOS(runtime.GOOS) {
	case runtimeOSDarwin:
		return platformDarwin, nil
	case runtimeOSLinux:
		return platformLinux, nil
	default:
		return "", fmt.Errorf("unsupported platform %q", runtime.GOOS)
	}
}

func newLogger(writer io.Writer) logger {
	if writer == nil {
		writer = io.Discard
	}

	return logger{writer: writer}
}

func (logger logger) event(event string, fields ...field) {
	_, _ = fmt.Fprintf(logger.writer, "deploy: event=%s", event)

	for _, current := range fields {
		_, _ = fmt.Fprintf(logger.writer, " %s=%s", current.Key, strconv.Quote(current.Value))
	}

	_, _ = io.WriteString(logger.writer, "\n")
}

func loadConfigFromEnv(
	targetPlatform platform,
	lookup func(string) (string, bool),
) (config, error) {
	homeDir, err := resolveHomeDir(lookup)
	if err != nil {
		return config{}, err
	}

	installBin, err := resolveInstallBin(lookup)
	if err != nil {
		return config{}, err
	}

	logPath := lookupString(lookup, "LOG_PATH")
	if logPath == "" {
		logPath = filepath.Join(homeDir, "Library", "Logs", "clyde-daemon.log")
	}

	cfg := config{
		Platform:        targetPlatform,
		ReloadOnly:      false,
		Home:            homeDir,
		InstallBin:      installBin,
		LogPath:         logPath,
		LaunchdLabel:    "",
		LaunchdPlist:    "",
		LaunchdDomain:   "",
		SystemdUnit:     "",
		SystemdUserUnit: "",
		Environment:     rootEnvironment(lookup),
	}

	switch targetPlatform {
	case platformDarwin:
		label := lookupString(lookup, "LAUNCHD_LABEL")
		if label == "" {
			label = defaultLaunchdLabel
		}

		domain := lookupString(lookup, "LAUNCHD_DOMAIN")
		if domain == "" {
			domain = "gui/" + strconv.Itoa(os.Getuid())
		}

		plist := lookupString(lookup, "LAUNCHD_PLIST")
		if plist == "" {
			plist = filepath.Join(homeDir, "Library", "LaunchAgents", label+".plist")
		}

		cfg.LaunchdLabel = label
		cfg.LaunchdDomain = domain
		cfg.LaunchdPlist = plist
	case platformLinux:
		unit := lookupString(lookup, "SYSTEMD_UNIT")
		if unit == "" {
			unit = defaultSystemdUnit
		}

		unitPath := lookupString(lookup, "SYSTEMD_USER_UNIT")
		if unitPath == "" {
			unitPath = systemdUnitPath(cfg, unit)
		}

		cfg.SystemdUnit = unit
		cfg.SystemdUserUnit = unitPath
	default:
		return config{}, fmt.Errorf("unsupported platform %q", targetPlatform)
	}

	return cfg, nil
}

func run(ctx context.Context, cfg config, deps dependencies) error {
	files := deps.fileSystem
	if files == nil {
		files = osFileSystem{}
	}

	commandRunner := deps.runner
	if commandRunner == nil {
		commandRunner = execRunner{}
	}

	stdout := deps.stdout
	if stdout == nil {
		stdout = io.Discard
	}

	stderr := deps.stderr
	if stderr == nil {
		stderr = io.Discard
	}

	executor := executor{
		config:              cfg,
		files:               files,
		runner:              commandRunner,
		logger:              newLogger(deps.logWriter),
		stdout:              stdout,
		stderr:              stderr,
		outcome:             outcome{action: actionUnset, reason: "", cause: causeUnset},
		compiledFingerprint: deps.compiledFingerprint,
		runningFingerprint:  deps.runningFingerprint,
		readinessProbe:      deps.readinessProbe,
		readinessTimeout:    deps.readinessTimeout,
		readinessInterval:   deps.readinessInterval,
		now:                 deps.now,
		wait:                deps.wait,
	}

	return executor.run(ctx)
}

func (executor *executor) run(ctx context.Context) (err error) {
	executor.logger.event(
		"main.start",
		field{Key: "platform", Value: string(executor.config.Platform)},
	)
	if executor.config.ReloadOnly {
		executor.logger.event("main.mode", field{Key: "reload_only", Value: "true"})
	}

	defer func() {
		fields := []field{
			{Key: "platform", Value: string(executor.config.Platform)},
			{Key: "action", Value: string(executor.outcome.action)},
			{Key: fieldKeyReason, Value: string(executor.outcome.reason)},
			{Key: fieldKeyCause, Value: string(executor.outcome.cause)},
		}
		if err != nil {
			fields = append(fields, field{Key: fieldKeyErr, Value: err.Error()})
			executor.logger.event("main.failed", fields...)

			return
		}

		executor.logger.event("main.done", fields...)
	}()

	switch executor.config.Platform {
	case platformDarwin:
		return executor.deployDarwin(ctx)
	case platformLinux:
		return executor.deployLinux(ctx)
	default:
		return fmt.Errorf("unsupported platform %q", executor.config.Platform)
	}
}

func (executor *executor) reloadOrRestart(ctx context.Context) error {
	built := executor.compiledFingerprint()
	if built == "" {
		executor.logger.event("branch.built_fingerprint_empty")
		return errors.New("installed binary returned an empty supervisor fingerprint")
	}

	executor.logger.event("branch.built_fingerprint_ready", field{Key: "value", Value: built})

	running, err := executor.runningFingerprint(ctx)
	if err != nil {
		executor.logger.event(
			"branch.stale_root_parent",
			field{Key: fieldKeyCause, Value: string(causeRunningFingerprintFailed)},
		)

		return executor.restartByPlatform(ctx, causeRunningFingerprintFailed)
	}

	if running == "" {
		executor.logger.event(
			"branch.stale_root_parent",
			field{Key: fieldKeyCause, Value: string(causeRunningFingerprintEmpty)},
		)

		return executor.restartByPlatform(ctx, causeRunningFingerprintEmpty)
	}

	executor.logger.event("branch.running_fingerprint_ready", field{Key: "value", Value: running})
	if running != built {
		executor.logger.event(
			"branch.stale_root_parent",
			field{Key: fieldKeyCause, Value: string(causeFingerprintMismatch)},
			field{Key: "built_supervisor", Value: built},
			field{Key: "running_supervisor", Value: running},
		)

		return executor.restartByPlatform(ctx, causeFingerprintMismatch)
	}

	executor.logger.event(
		"branch.worker_reload",
		field{Key: "built_supervisor", Value: built},
		field{Key: "running_supervisor", Value: running},
	)

	return executor.reloadDaemon(ctx, built, running)
}

func (executor *executor) restartByPlatform(ctx context.Context, currentCause cause) error {
	switch executor.config.Platform {
	case platformDarwin:
		return executor.restartDarwinService(ctx, reasonStaleRootParent, currentCause)
	case platformLinux:
		return executor.restartLinuxService(ctx, reasonStaleRootParent, currentCause)
	default:
		return fmt.Errorf("unsupported platform %q", executor.config.Platform)
	}
}

func (executor *executor) reloadDaemon(ctx context.Context, built string, running string) error {
	executor.outcome = outcome{
		action: actionReloadDaemon,
		reason: reasonWorkerReload,
		cause:  causeUnset,
	}
	executor.logger.event(
		"action.reload_daemon.selected",
		field{Key: fieldKeyReason, Value: string(reasonWorkerReload)},
		field{Key: "built_supervisor", Value: built},
		field{Key: "running_supervisor", Value: running},
	)
	if err := executor.runActionCommand(
		ctx,
		"action.reload_daemon.command",
		command{name: executor.config.InstallBin, args: []string{"daemon", "reload"}},
	); err != nil {
		return err
	}

	var statusOutput string
	switch executor.config.Platform {
	case platformDarwin:
		output, err := executor.runActionCommandWithOutput(
			ctx,
			"action.reload_daemon.darwin.status",
			command{
				name: launchctlCommand,
				args: []string{launchctlPrintArgument, executor.darwinTarget()},
			},
		)
		if err != nil {
			return err
		}

		statusOutput = output
	case platformLinux:
		output, err := executor.runActionCommandWithOutput(
			ctx,
			"action.reload_daemon.linux.status",
			command{
				name: systemctlCommand,
				args: []string{
					systemctlUserFlag,
					systemctlStatusArgument,
					executor.config.SystemdUnit,
					systemctlNoPagerFlag,
				},
			},
		)
		if err != nil {
			return err
		}

		statusOutput = output
	default:
		return fmt.Errorf("unsupported platform %q", executor.config.Platform)
	}

	if err := executor.waitForReady(
		ctx,
		"action.reload_daemon.readiness",
		built,
		statusOutput,
	); err != nil {
		return err
	}

	executor.logger.event(
		"action.reload_daemon.done",
		field{Key: fieldKeyReason, Value: string(reasonWorkerReload)},
		field{Key: "built_supervisor", Value: built},
		field{Key: "running_supervisor", Value: running},
	)

	return nil
}

func (executor *executor) refuseDeployRequired(currentCause cause) error {
	executor.outcome = outcome{
		action: actionRefuse,
		reason: reasonDeployRequired,
		cause:  currentCause,
	}
	executor.logger.event(
		"action.refuse.selected",
		field{Key: fieldKeyReason, Value: string(reasonDeployRequired)},
		field{Key: fieldKeyCause, Value: string(currentCause)},
	)

	return fmt.Errorf(
		"daemon deploy reload-only requires `make deploy` first (cause=%s)",
		currentCause,
	)
}

func (executor *executor) runQuietCommand(ctx context.Context, step string, current command) error {
	_, err := executor.runQuietCommandWithOutput(ctx, step, current)

	return err
}

func (executor *executor) runActionCommand(
	ctx context.Context,
	step string,
	current command,
) error {
	_, err := executor.runActionCommandWithOutput(ctx, step, current)

	return err
}

func (executor *executor) runActionCommandWithOutput(
	ctx context.Context,
	step string,
	current command,
) (string, error) {
	executor.logger.event(step+".start", field{Key: fieldKeyCommand, Value: current.display()})
	result := executor.runner.run(ctx, current)
	if result.success() {
		writeCommandOutput(executor.stdout, result.output)
		executor.logger.event(
			step+".success",
			field{Key: fieldKeyCommand, Value: current.display()},
		)

		return result.output, nil
	}

	writeCommandOutput(executor.stderr, result.output)
	err := newCommandRunError(step, current, result)
	executor.logger.event(
		step+".failed",
		field{Key: fieldKeyCommand, Value: current.display()},
		field{Key: fieldKeyStatus, Value: strconv.Itoa(result.normalizedExitCode())},
		field{Key: fieldKeyOutput, Value: strings.TrimSpace(result.output)},
		field{Key: fieldKeyErr, Value: err.Error()},
	)

	return result.output, err
}

func (executor *executor) runQuietCommandWithOutput(
	ctx context.Context,
	step string,
	current command,
) (string, error) {
	executor.logger.event(step+".start", field{Key: fieldKeyCommand, Value: current.display()})
	result := executor.runner.run(ctx, current)
	if result.success() {
		executor.logger.event(
			step+".success",
			field{Key: fieldKeyCommand, Value: current.display()},
		)

		return result.output, nil
	}

	err := newCommandRunError(step, current, result)
	executor.logger.event(
		step+".failed",
		field{Key: fieldKeyCommand, Value: current.display()},
		field{Key: fieldKeyStatus, Value: strconv.Itoa(result.normalizedExitCode())},
		field{Key: fieldKeyOutput, Value: strings.TrimSpace(result.output)},
		field{Key: fieldKeyErr, Value: err.Error()},
	)

	return result.output, err
}

func (executor *executor) renderTemplate(template string, label string) []byte {
	executor.logger.event("template.render", field{Key: fieldKeyLabel, Value: label})
	replacer := strings.NewReplacer(
		"@@BIN_PATH@@",
		executor.config.InstallBin,
		"@@HOME@@",
		executor.config.Home,
		"@@LABEL@@",
		label,
		"@@LOG_PATH@@",
		executor.config.LogPath,
		"@@ROOT_ENV@@",
		executor.renderRootEnvironment(),
	)

	return []byte(replacer.Replace(template))
}

func resolveHomeDir(lookup func(string) (string, bool)) (string, error) {
	if home := lookupString(lookup, "HOME"); home != "" {
		return home, nil
	}

	currentUser, err := user.Current()
	if err != nil {
		slog.Warn("deploy.resolve_home_failed", "err", err)
		return "", fmt.Errorf("resolve current user: %w", err)
	}

	if strings.TrimSpace(currentUser.HomeDir) == "" {
		return "", errors.New("empty home dir")
	}

	return currentUser.HomeDir, nil
}

func resolveInstallBin(lookup func(string) (string, bool)) (string, error) {
	if installBin := lookupString(lookup, "INSTALL_BIN"); installBin != "" {
		return installBin, nil
	}

	path, err := os.Executable()
	if err != nil {
		slog.Warn("deploy.resolve_install_bin_failed", "err", err)
		return "", fmt.Errorf("resolve executable path: %w", err)
	}

	return path, nil
}

func lookupString(lookup func(string) (string, bool), key string) string {
	if lookup == nil {
		return ""
	}

	value, ok := lookup(key)
	if !ok {
		return ""
	}

	return strings.TrimSpace(value)
}

func writeCommandOutput(writer io.Writer, output string) {
	if writer == nil || output == "" {
		return
	}

	_, _ = io.WriteString(writer, output)
	if !strings.HasSuffix(output, "\n") {
		_, _ = io.WriteString(writer, "\n")
	}
}

type osFileSystem struct{}

func (osFileSystem) remove(path string) error {
	slog.Debug("deploy.fs.remove", "path", path)
	if err := os.Remove(path); err != nil {
		slog.Warn("deploy.fs.remove_failed", "path", path, "err", err)
		return fmt.Errorf("remove service file %s: %w", path, err)
	}

	return nil
}

func (osFileSystem) readFile(path string) ([]byte, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		slog.Warn("deploy.fs.read_file_failed", "path", path, "err", err)
		return nil, fmt.Errorf("read file %s: %w", path, err)
	}

	return body, nil
}

func (osFileSystem) writeFile(path string, body []byte, perm os.FileMode) error {
	if err := os.WriteFile(path, body, perm); err != nil {
		slog.Warn("deploy.fs.write_file_failed", "path", path, "err", err)
		return fmt.Errorf("write file %s: %w", path, err)
	}

	return nil
}

func (osFileSystem) mkdirAll(path string, perm os.FileMode) error {
	if err := os.MkdirAll(path, perm); err != nil {
		slog.Warn("deploy.fs.mkdir_all_failed", "path", path, "err", err)
		return fmt.Errorf("mkdir %s: %w", path, err)
	}

	return nil
}

func (osFileSystem) pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}

	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	slog.Warn("deploy.fs.path_exists_failed", "path", path, "err", err)

	return false, fmt.Errorf("stat %s: %w", path, err)
}

type execRunner struct{}

func (execRunner) run(ctx context.Context, current command) commandResult {
	slog.DebugContext(ctx, "deploy.exec_runner.run", "command", current.display())
	// #nosec G204
	cmd := exec.CommandContext(ctx, current.name, current.args...)
	output, err := cmd.CombinedOutput()
	result := commandResult{
		output:   string(output),
		exitCode: 0,
		err:      err,
	}
	if err == nil {
		return result
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.exitCode = exitErr.ExitCode()
		return result
	}

	result.exitCode = -1

	return result
}

func (result commandResult) success() bool {
	return result.err == nil && result.exitCode == 0
}

func (result commandResult) normalizedExitCode() int {
	if result.exitCode != 0 {
		return result.exitCode
	}

	if result.err != nil {
		return -1
	}

	return 0
}

type commandRunError struct {
	step    string
	command command
	result  commandResult
}

func newCommandRunError(step string, current command, result commandResult) *commandRunError {
	return &commandRunError{
		step:    step,
		command: current,
		result:  result,
	}
}

func (err *commandRunError) Error() string {
	if err.result.err != nil {
		return fmt.Sprintf("%s failed for %s: %v", err.step, err.command.display(), err.result.err)
	}

	return fmt.Sprintf(
		"%s failed for %s with exit code %d",
		err.step,
		err.command.display(),
		err.result.normalizedExitCode(),
	)
}

func (current command) display() string {
	if len(current.args) == 0 {
		return strconv.Quote(current.name)
	}

	parts := make([]string, 0, len(current.args)+1)

	parts = append(parts, shellQuote(current.name))
	for _, arg := range current.args {
		parts = append(parts, shellQuote(arg))
	}

	return strings.Join(parts, " ")
}

func shellQuote(raw string) string {
	if raw == "" {
		return `""`
	}

	if strings.IndexFunc(
		raw,
		func(r rune) bool {
			switch {
			case r >= 'a' && r <= 'z':
				return false
			case r >= 'A' && r <= 'Z':
				return false
			case r >= '0' && r <= '9':
				return false
			case strings.ContainsRune("._/:=-", r):
				return false
			default:
				return true
			}
		},
	) == -1 {
		return raw
	}

	return strconv.Quote(raw)
}
