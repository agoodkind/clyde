// Package ciautoupdate verifies that Clyde installs the workflow's target
// release or a release that GitHub published later.
package ciautoupdate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"goodkind.io/go-makefile/selfupdate"
)

const (
	commitPrefixLength  = 8
	minimumReleases     = 2
	maxLogLineBytes     = 1 << 20
	githubAPIBaseURL    = "https://api.github.com"
	releaseTimeout      = 30 * time.Second
	maxReleaseAttempts  = 10
	maxUpdateAttempts   = 120
	pollInterval        = 5 * time.Second
	maxGitHubBodyBytes  = 4 << 20
	diagnosticLineCount = 200
	testRootParent      = "/tmp"
	testRootPattern     = "clyde-auto-update-"
	processStopTimeout  = 15 * time.Second
)

const daemonConfig = `[logging]
level = "debug"

[adapter]
enabled = false

[mitm]
enabled_default = false
`

var (
	errReleaseOrder    = errors.New("GitHub did not confirm a newer published release")
	errMissingVariable = errors.New("missing required environment variable")
	errShortCommit     = errors.New("GITHUB_SHA must contain at least eight characters")
	errCommitMismatch  = errors.New("release commit does not match the workflow commit")
	errMissingRelease  = errors.New("cannot find published release")
	errMissingPrevious = errors.New("cannot find preceding release")
	errManualReleases  = errors.New("manual run requires at least two published releases")
	errReleaseRequest  = errors.New("GitHub release request failed")
	errUnknownTag      = errors.New("cannot resolve tag to a commit")
	errVersionMismatch = errors.New("unexpected initial version")
	errWaitPanic       = errors.New("panic while waiting for daemon")
	errDaemonExited    = errors.New("daemon exited before applying the update")
	errUpdateTimeout   = errors.New("automatic update did not apply within ten minutes")
	errUnsafeRoot      = errors.New("refusing to remove a directory outside the test root")
)

type environment struct {
	repository string
	commit     string
	refType    string
	refName    string
	token      string
	manual     bool
}

type githubRelease struct {
	TagName     string    `json:"tag_name"`
	Draft       bool      `json:"draft"`
	PublishedAt time.Time `json:"published_at"`
}

type releaseSelection struct {
	target   string
	previous string
}

type childProcess struct {
	process  *os.Process
	done     chan error
	finished bool
	result   error
}

type updateCheck struct {
	environment environment
	repository  string
	testRoot    string
	testHome    string
	fakeBinDir  string
	installBin  string
	daemonLog   string
	stateRoot   string
	configRoot  string
	cacheRoot   string
	runtimeRoot string
	stdout      io.Writer
	stderr      io.Writer
	child       *childProcess
}

// Run checks the installed Clyde version after an automatic update.
//
// The binary and updater must agree on the applied tag. If another workflow
// publishes a newer release, Run reports the version that Clyde installed.
//
// Output:
//
//	testing automatic update from 202612222237-222-7b3974d6 to 202612222238-223-b8149196
//	automatic update applied: 202612222240-224-086cde41
func Run() error {
	if isServiceManagerInvocation(os.Args[0]) {
		return nil
	}

	slog.Info("ci.auto_update.invoked", "component", "ci.auto_update")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return run(ctx, os.Getenv, os.Stdout, os.Stderr)
}

func run(
	ctx context.Context,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	env, err := loadEnvironment(getenv)
	if err != nil {
		return err
	}

	repository, err := commandOutput(ctx, "", nil, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}

	testRoot, err := os.MkdirTemp(testRootParent, testRootPattern)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"ci.auto_update.root_create_failed",
			"component",
			"ci.auto_update",
			"err",
			err,
		)

		return fmt.Errorf("create test root: %w", err)
	}

	check := &updateCheck{
		environment: env,
		repository:  repository,
		testRoot:    testRoot,
		testHome:    filepath.Join(testRoot, "home"),
		fakeBinDir:  filepath.Join(testRoot, "fake-bin"),
		installBin:  filepath.Join(testRoot, "bin", "clyde"),
		daemonLog:   filepath.Join(testRoot, "daemon.log"),
		stateRoot:   filepath.Join(testRoot, "state"),
		configRoot:  filepath.Join(testRoot, "config"),
		cacheRoot:   filepath.Join(testRoot, "cache"),
		runtimeRoot: filepath.Join(testRoot, "run"),
		stdout:      stdout,
		stderr:      stderr,
		child:       nil,
	}
	var cleanupErr error
	runErr := func() error {
		defer func() { cleanupErr = check.cleanup() }()

		return check.execute(ctx)
	}()

	return errors.Join(runErr, cleanupErr)
}

func (check *updateCheck) execute(ctx context.Context) error {
	if err := check.prepareDirectories(); err != nil {
		return err
	}

	selection, err := check.fetchReleaseSelection(ctx)
	if err != nil {
		return err
	}

	targetCommit, err := check.resolveTagCommit(ctx, selection.target)
	if err != nil {
		return err
	}

	previousCommit, err := check.resolveTagCommit(ctx, selection.previous)
	if err != nil {
		return err
	}

	if targetCommit != check.environment.commit {
		slog.ErrorContext(
			ctx,
			"ci.auto_update.commit_mismatch",
			"tag",
			selection.target,
			"err",
			errCommitMismatch,
		)

		return fmt.Errorf(
			"%w: %s resolves to %s, expected %s",
			errCommitMismatch,
			selection.target,
			targetCommit,
			check.environment.commit,
		)
	}

	fmt.Fprintf(
		check.stdout,
		"testing automatic update from %s to %s\n",
		selection.previous,
		selection.target,
	)
	if err := check.buildOldBinary(ctx, selection.previous, previousCommit); err != nil {
		return err
	}

	if err := check.installFakeServiceManagers(); err != nil {
		return err
	}

	if err := check.startDaemon(ctx); err != nil {
		return err
	}

	appliedTag, err := check.waitForUpdate(ctx, selection.target)
	if err != nil {
		check.printDiagnostics()

		return err
	}

	fmt.Fprintf(check.stdout, "automatic update applied: %s\n", appliedTag)

	return nil
}

func loadEnvironment(getenv func(string) string) (environment, error) {
	env := environment{
		repository: strings.TrimSpace(getenv("GITHUB_REPOSITORY")),
		commit:     strings.TrimSpace(getenv("GITHUB_SHA")),
		refType:    strings.TrimSpace(getenv("GITHUB_REF_TYPE")),
		refName:    strings.TrimSpace(getenv("GITHUB_REF_NAME")),
		token:      strings.TrimSpace(getenv("GH_TOKEN")),
		manual:     strings.TrimSpace(getenv("GITHUB_EVENT_NAME")) == "workflow_dispatch",
	}

	required := []struct {
		name  string
		value string
	}{
		{name: "GITHUB_REPOSITORY", value: env.repository},
		{name: "GITHUB_SHA", value: env.commit},
		{name: "GITHUB_REF_TYPE", value: env.refType},
		{name: "GITHUB_REF_NAME", value: env.refName},
		{name: "GH_TOKEN", value: env.token},
	}
	for _, variable := range required {
		if variable.value == "" {
			slog.Error(
				"ci.auto_update.missing_variable",
				"variable",
				variable.name,
				"err",
				errMissingVariable,
			)

			return environment{}, fmt.Errorf("%w: %s", errMissingVariable, variable.name)
		}
	}

	if len(env.commit) < commitPrefixLength {
		return environment{}, errShortCommit
	}

	return env, nil
}

func selectReleases(releases []githubRelease, env environment) (releaseSelection, error) {
	eligible := make([]githubRelease, 0, len(releases))
	for _, release := range releases {
		if !release.Draft {
			eligible = append(eligible, release)
		}
	}

	sort.SliceStable(
		eligible,
		func(i int, j int) bool {
			return eligible[i].PublishedAt.After(eligible[j].PublishedAt)
		},
	)
	if env.manual {
		if len(eligible) < minimumReleases {
			return releaseSelection{}, errManualReleases
		}

		return releaseSelection{target: eligible[0].TagName, previous: eligible[1].TagName}, nil
	}

	target := ""
	if env.refType == "tag" {
		target = env.refName
	} else {
		commitSuffix := env.commit[:commitPrefixLength]

		for _, release := range eligible {
			if strings.HasSuffix(release.TagName, "-"+commitSuffix) {
				target = release.TagName

				break
			}
		}
	}

	if target == "" {
		slog.Warn("ci.auto_update.release_missing", "commit", env.commit, "err", errMissingRelease)

		return releaseSelection{}, fmt.Errorf("%w for commit %s", errMissingRelease, env.commit)
	}

	for index, release := range eligible {
		if release.TagName != target {
			continue
		}

		if index+1 >= len(eligible) {
			return releaseSelection{}, fmt.Errorf("%w for %s", errMissingPrevious, target)
		}

		return releaseSelection{target: target, previous: eligible[index+1].TagName}, nil
	}

	return releaseSelection{}, fmt.Errorf("%w: %s", errMissingRelease, target)
}

func (check *updateCheck) fetchReleaseSelection(ctx context.Context) (releaseSelection, error) {
	client := &http.Client{Timeout: releaseTimeout}
	var lastErr error

	for attempt := 1; attempt <= maxReleaseAttempts; attempt++ {
		releases, err := fetchGitHubReleases(ctx, client, check.environment)
		if err == nil {
			selection, selectErr := selectReleases(releases, check.environment)
			if selectErr == nil {
				return selection, nil
			}

			lastErr = selectErr
		} else {
			lastErr = err
		}

		fmt.Fprintf(check.stderr, "release selection attempt %d failed: %v\n", attempt, lastErr)
		if err := wait(ctx, pollInterval); err != nil {
			return releaseSelection{}, err
		}
	}

	slog.WarnContext(
		ctx,
		"ci.auto_update.release_selection_failed",
		"component",
		"ci.auto_update",
		"err",
		lastErr,
	)

	return releaseSelection{}, fmt.Errorf("resolve target and preceding releases: %w", lastErr)
}

func fetchGitHubReleases(
	ctx context.Context,
	client *http.Client,
	env environment,
) ([]githubRelease, error) {
	slog.DebugContext(
		ctx,
		"ci.auto_update.release_fetch_started",
		"component",
		"ci.auto_update",
		"repository",
		env.repository,
	)
	requestURL := githubAPIBaseURL + "/repos/" + env.repository + "/releases?per_page=100"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		slog.WarnContext(
			ctx,
			"ci.auto_update.release_request_failed",
			"component",
			"ci.auto_update",
			"repository",
			env.repository,
			"err",
			err,
		)

		return nil, fmt.Errorf("build GitHub releases request: %w", err)
	}

	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("Authorization", "Bearer "+env.token)
	request.Header.Set("X-Github-Api-Version", "2022-11-28")
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("query GitHub releases: %w", err)
	}

	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s", errReleaseRequest, response.Status)
	}

	var releases []githubRelease
	reader := io.LimitReader(response.Body, maxGitHubBodyBytes)
	if err := json.NewDecoder(reader).Decode(&releases); err != nil {
		return nil, fmt.Errorf("decode GitHub releases: %w", err)
	}

	return releases, nil
}

func (check *updateCheck) prepareDirectories() error {
	for _, directory := range []string{
		check.testHome,
		check.fakeBinDir,
		filepath.Dir(check.installBin),
		check.stateRoot,
		check.configRoot,
		check.cacheRoot,
		check.runtimeRoot,
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			slog.Warn(
				"ci.auto_update.directory_create_failed",
				"component",
				"ci.auto_update",
				"path",
				directory,
				"err",
				err,
			)

			return fmt.Errorf("create test directory %s: %w", directory, err)
		}
	}

	configPath := filepath.Join(check.configRoot, "clyde", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		return fmt.Errorf("create daemon config directory: %w", err)
	}

	if err := os.WriteFile(configPath, []byte(daemonConfig), 0o600); err != nil {
		return fmt.Errorf("write daemon config: %w", err)
	}

	return nil
}

func (check *updateCheck) resolveTagCommit(ctx context.Context, tag string) (string, error) {
	commit, err := commandOutput(ctx, check.repository, nil, "git", "rev-list", "-n", "1", tag)
	if err != nil {
		return "", err
	}

	if commit == "" {
		slog.ErrorContext(ctx, "ci.auto_update.unknown_tag", "tag", tag, "err", errUnknownTag)

		return "", fmt.Errorf("%w: %s", errUnknownTag, tag)
	}

	return commit, nil
}

func (check *updateCheck) buildOldBinary(
	ctx context.Context,
	previousTag string,
	previousCommit string,
) error {
	linkFlags := strings.Join(
		[]string{
			"-X goodkind.io/gklog/version.Version=" + previousTag,
			"-X goodkind.io/gklog/version.Commit=" + previousCommit,
			"-X goodkind.io/gklog/version.Dirty=false",
			"-X goodkind.io/gklog/version.BinHash=ci-old-build",
		},
		" ",
	)
	env := replaceEnvironment(os.Environ(), map[string]string{"CGO_ENABLED": "1"})
	if _, err := commandOutput(
		ctx,
		check.repository,
		env,
		"go",
		"build",
		"-trimpath",
		"-ldflags",
		linkFlags,
		"-o",
		check.installBin,
		"./cmd/clyde",
	); err != nil {
		return err
	}

	version, err := binaryVersion(ctx, check.repository, check.installBin)
	if err != nil {
		return err
	}

	wantVersion := "clyde version " + previousTag
	if version != wantVersion {
		slog.ErrorContext(
			ctx,
			"ci.auto_update.version_mismatch",
			"version",
			version,
			"err",
			errVersionMismatch,
		)

		return fmt.Errorf("%w: got %q, expected %q", errVersionMismatch, version, wantVersion)
	}

	return nil
}

func (check *updateCheck) installFakeServiceManagers() error {
	executable, err := os.Executable()
	if err != nil {
		slog.Warn(
			"ci.auto_update.executable_resolve_failed",
			"component",
			"ci.auto_update",
			"err",
			err,
		)

		return fmt.Errorf("resolve CI executable: %w", err)
	}

	for _, name := range []string{"launchctl", "systemctl"} {
		path := filepath.Join(check.fakeBinDir, name)
		if err := os.Symlink(executable, path); err != nil {
			return fmt.Errorf("create fake service manager %s: %w", name, err)
		}
	}

	return nil
}

func isServiceManagerInvocation(path string) bool {
	name := filepath.Base(path)

	return name == "launchctl" || name == "systemctl"
}

func (check *updateCheck) startDaemon(ctx context.Context) error {
	logFile, err := os.OpenFile(check.daemonLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		slog.WarnContext(
			ctx,
			"ci.auto_update.daemon_log_create_failed",
			"component",
			"ci.auto_update",
			"path",
			check.daemonLog,
			"err",
			err,
		)

		return fmt.Errorf("create daemon log: %w", err)
	}

	// #nosec G204 -- installBin is created under the validated temporary root.
	command := exec.CommandContext(context.WithoutCancel(ctx), check.installBin, "daemon", "run")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	path := check.fakeBinDir + string(os.PathListSeparator) + os.Getenv("PATH")
	command.Env = replaceEnvironment(
		os.Environ(),
		map[string]string{
			"HOME":            check.testHome,
			"PATH":            path,
			"XDG_CACHE_HOME":  check.cacheRoot,
			"XDG_CONFIG_HOME": check.configRoot,
			"XDG_RUNTIME_DIR": check.runtimeRoot,
			"XDG_STATE_HOME":  check.stateRoot,
		},
	)
	command.Stdout = logFile
	command.Stderr = logFile
	if err := command.Start(); err != nil {
		_ = logFile.Close()

		return fmt.Errorf("start daemon: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		var waitErr error
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.ErrorContext(
					ctx,
					"ci.auto_update.daemon_wait_panic",
					"component",
					"ci.auto_update",
					"err",
					fmt.Sprintf("panic: %v", recovered),
				)
				waitErr = fmt.Errorf("%w: %v", errWaitPanic, recovered)
			}

			if closeErr := logFile.Close(); waitErr == nil {
				waitErr = closeErr
			}

			done <- waitErr
		}()
		waitErr = command.Wait()
	}()
	check.child = &childProcess{
		process:  command.Process,
		done:     done,
		finished: false,
		result:   nil,
	}

	return nil
}

func (process *childProcess) status() (error, bool) {
	if process == nil {
		return nil, true
	}

	if process.finished {
		return process.result, true
	}

	select {
	case process.result = <-process.done:
		process.finished = true

		return process.result, true
	default:
		return nil, false
	}
}

func (process *childProcess) stop() error {
	if process == nil || process.finished {
		return nil
	}

	processGroupID := -process.process.Pid
	if err := syscall.Kill(processGroupID, syscall.SIGTERM); err != nil &&
		!errors.Is(err, syscall.ESRCH) {
		slog.Warn(
			"ci.auto_update.daemon_signal_failed",
			"component",
			"ci.auto_update",
			"pid",
			process.process.Pid,
			"err",
			err,
		)

		return fmt.Errorf("signal daemon process group: %w", err)
	}

	timer := time.NewTimer(processStopTimeout)
	defer timer.Stop()
	select {
	case process.result = <-process.done:
		process.finished = true

		return nil
	case <-timer.C:
	}

	if err := syscall.Kill(processGroupID, syscall.SIGKILL); err != nil &&
		!errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill daemon process group: %w", err)
	}

	process.result = <-process.done
	process.finished = true

	return nil
}

func (check *updateCheck) waitForUpdate(ctx context.Context, targetTag string) (string, error) {
	statePath := check.updateStatePath()
	client := &http.Client{Timeout: releaseTimeout}
	fetchReleases := func() ([]githubRelease, error) {
		return fetchGitHubReleases(ctx, client, check.environment)
	}

	for attempt := 1; attempt <= maxUpdateAttempts; attempt++ {
		version, versionErr := binaryVersion(ctx, check.repository, check.installBin)
		state, stateErr := selfupdate.LoadState(statePath)
		if stateErr != nil {
			slog.WarnContext(
				ctx,
				"ci.auto_update.state_load_failed",
				"component",
				"ci.auto_update",
				"path",
				statePath,
				"err",
				stateErr,
			)
		} else if versionErr == nil {
			applied, err := confirmedUpdate(targetTag, version, state, fetchReleases)
			if err != nil {
				return "", err
			}

			if applied {
				return state.AppliedTag, nil
			}
		}

		if processErr, exited := check.child.status(); exited {
			if processErr == nil {
				return "", errDaemonExited
			}

			slog.WarnContext(
				ctx,
				"ci.auto_update.daemon_exited",
				"component",
				"ci.auto_update",
				"err",
				processErr,
			)

			return "", fmt.Errorf("daemon exited before applying the update: %w", processErr)
		}

		if err := wait(ctx, pollInterval); err != nil {
			return "", err
		}
	}

	return "", errUpdateTimeout
}

func confirmedUpdate(
	targetTag string,
	version string,
	state selfupdate.State,
	fetchReleases func() ([]githubRelease, error),
) (bool, error) {
	if state.LastResult != "applied" || state.AppliedTag == "" {
		return false, nil
	}

	if version != "clyde version "+state.AppliedTag {
		return false, nil
	}

	if state.AppliedTag == targetTag {
		return true, nil
	}

	// Another workflow can publish a release after this job selects its target.
	releases, err := fetchReleases()
	if err != nil {
		slog.Warn("ci.auto_update.release_lookup_failed", "tag", state.AppliedTag, "err", err)

		return false, fmt.Errorf("verify applied release %s: %w", state.AppliedTag, err)
	}

	target := publishedAt(releases, targetTag)
	if target.IsZero() || !publishedAt(releases, state.AppliedTag).After(target) {
		return false, fmt.Errorf(
			"%w: applied %s, target %s",
			errReleaseOrder,
			state.AppliedTag,
			targetTag,
		)
	}

	return true, nil
}

func publishedAt(releases []githubRelease, tag string) time.Time {
	for _, release := range releases {
		if !release.Draft && release.TagName == tag {
			return release.PublishedAt
		}
	}

	return time.Time{}
}

func (check *updateCheck) updateStatePath() string {
	return filepath.Join(check.stateRoot, "clyde", "update-state.json")
}

func (check *updateCheck) printDiagnostics() {
	fmt.Fprintln(check.stderr, "daemon output:")
	lines, err := tailLines(check.daemonLog, diagnosticLineCount)
	if err != nil {
		fmt.Fprintf(check.stderr, "(unavailable: %v)\n", err)
	} else {
		for _, line := range lines {
			fmt.Fprintln(check.stderr, line)
		}
	}

	fmt.Fprintln(check.stderr, "daemon structured log:")
	lines, err = tailStructuredLogs(filepath.Join(check.stateRoot, "clyde"), diagnosticLineCount)
	if err != nil {
		fmt.Fprintf(check.stderr, "(unavailable: %v)\n", err)
	} else {
		for _, line := range lines {
			fmt.Fprintln(check.stderr, line)
		}
	}

	fmt.Fprintln(check.stderr, "update state:")
	content, err := os.ReadFile(check.updateStatePath())
	if err != nil {
		fmt.Fprintf(check.stderr, "(unavailable: %v)\n", err)

		return
	}

	_, _ = check.stderr.Write(content)
}

// tailStructuredLogs merges the process log and the concern logs by time.
func tailStructuredLogs(root string, count int) ([]string, error) {
	type record struct {
		Time time.Time `json:"time"`
		line string
	}

	var records []record
	if err := filepath.WalkDir(
		root,
		func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".jsonl") {
				return err
			}

			lines, err := tailLines(path, count)
			if err != nil {
				return err
			}

			for _, line := range lines {
				parsed := record{Time: time.Time{}, line: line}
				if json.Unmarshal([]byte(line), &parsed) == nil {
					records = append(records, parsed)
				}
			}

			return nil
		},
	); err != nil {
		slog.Warn(
			"ci.auto_update.diagnostic_walk_failed",
			"component",
			"ci.auto_update",
			"path",
			root,
			"err",
			err,
		)

		return nil, fmt.Errorf("read structured logs under %s: %w", root, err)
	}

	slices.SortStableFunc(
		records,
		func(left, right record) int { return left.Time.Compare(right.Time) },
	)
	records = records[max(0, len(records)-count):]
	lines := make([]string, 0, len(records))

	for _, parsed := range records {
		lines = append(lines, parsed.line)
	}

	return lines, nil
}

func tailLines(path string, count int) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		slog.Warn(
			"ci.auto_update.diagnostic_open_failed",
			"component",
			"ci.auto_update",
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	defer func() { _ = file.Close() }()
	lines := make([]string, 0, count)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, bufio.MaxScanTokenSize), maxLogLineBytes)

	for scanner.Scan() {
		if len(lines) == count {
			copy(lines, lines[1:])
			lines[count-1] = scanner.Text()

			continue
		}

		lines = append(lines, scanner.Text())
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", path, err)
	}

	return lines, nil
}

func (check *updateCheck) cleanup() error {
	var cleanupErrors []error
	if check.child != nil {
		if err := check.child.stop(); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
	}

	if err := removeTestRoot(check.testRoot); err != nil {
		cleanupErrors = append(cleanupErrors, err)
	}

	err := errors.Join(cleanupErrors...)
	if err != nil {
		slog.Warn("ci.auto_update.cleanup_failed", "component", "ci.auto_update", "err", err)
	}

	return err
}

func removeTestRoot(path string) error {
	cleaned := filepath.Clean(path)
	relative, err := filepath.Rel(testRootParent, cleaned)
	if err != nil {
		slog.Warn(
			"ci.auto_update.root_resolve_failed",
			"component",
			"ci.auto_update",
			"path",
			path,
			"err",
			err,
		)

		return fmt.Errorf("resolve test root %s: %w", path, err)
	}

	if relative == "." || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("%w: %s", errUnsafeRoot, path)
	}

	if !strings.HasPrefix(filepath.Base(cleaned), testRootPattern) {
		return fmt.Errorf("%w: %s", errUnsafeRoot, path)
	}

	if err := os.RemoveAll(cleaned); err != nil {
		return fmt.Errorf("remove test root %s: %w", cleaned, err)
	}

	return nil
}

func commandOutput(
	ctx context.Context,
	directory string,
	environment []string,
	name string,
	args ...string,
) (string, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = directory
	if environment != nil {
		command.Env = environment
	}

	output, err := command.CombinedOutput()
	if err != nil {
		slog.WarnContext(
			ctx,
			"ci.auto_update.command_failed",
			"component",
			"ci.auto_update",
			"command",
			name,
			"err",
			err,
		)

		return "", fmt.Errorf("run %s: %w: %s", name, err, strings.TrimSpace(string(output)))
	}

	return strings.TrimSpace(string(output)), nil
}

func binaryVersion(ctx context.Context, directory string, binary string) (string, error) {
	command := exec.CommandContext(ctx, binary, "--version")
	command.Dir = directory
	var stdout strings.Builder
	var stderr strings.Builder
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		slog.WarnContext(
			ctx,
			"ci.auto_update.version_failed",
			"component",
			"ci.auto_update",
			"binary",
			binary,
			"err",
			err,
		)

		return "", fmt.Errorf(
			"run %s --version: %w: %s",
			binary,
			err,
			strings.TrimSpace(stderr.String()),
		)
	}

	return strings.TrimSpace(stdout.String()), nil
}

func replaceEnvironment(current []string, replacements map[string]string) []string {
	result := make([]string, 0, len(current)+len(replacements))
	for _, entry := range current {
		name, _, found := strings.Cut(entry, "=")
		if found {
			if _, replaced := replacements[name]; replaced {
				continue
			}
		}

		result = append(result, entry)
	}

	for name, value := range replacements {
		result = append(result, name+"="+value)
	}

	return result
}

func wait(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		slog.WarnContext(
			ctx,
			"ci.auto_update.wait_interrupted",
			"component",
			"ci.auto_update",
			"err",
			ctx.Err(),
		)

		return fmt.Errorf("wait interrupted: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}
