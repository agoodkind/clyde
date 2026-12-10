package daemonsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// EnvReloadChild marks a daemon worker that was spawned during reload.
	EnvReloadChild = "CLYDE_DAEMON_RELOAD_CHILD"
	// EnvInheritedListeners carries the inherited listener table for a worker.
	EnvInheritedListeners = "CLYDE_DAEMON_INHERITED_LISTENERS"
	// EnvReadyFD carries the readiness pipe file descriptor number for a worker.
	EnvReadyFD = "CLYDE_DAEMON_READY_FD"
	// EnvSupervisorSocket carries the supervisor control socket path for a worker.
	EnvSupervisorSocket = "CLYDE_DAEMON_SUPERVISOR_SOCKET"
)

const (
	buildFingerprintDefault = "development"
	controlOperationStatus  = "status"
	controlOperationReplace = "replace_daemon_worker"
	// controlOperationRebind spawns a replacement worker that binds its
	// config-driven listeners fresh, for a config edit that changes a listener
	// address. It uses the same spawn path as replace; the worker decides which
	// listener file descriptors to inherit (only the daemon control socket) and
	// which to leave for a fresh bind.
	controlOperationRebind = "rebind"
	// controlOperationAbort stops a replacement worker that did not become
	// ready and makes the worker it replaced current again.
	controlOperationAbort = "abort_replacement"
	requestTimeout        = 5 * time.Second
	workerReadyTimeout    = 5 * time.Second
	workerStopTimeout     = 5 * time.Second
	// controlLengthPrefixBytes is the fixed big-endian length header written
	// before a control request body so the receiver knows the exact body size.
	controlLengthPrefixBytes = 4
	// maxControlRequestBytes bounds a control request body so a corrupt or
	// oversized length prefix cannot force a huge allocation on the receiver.
	maxControlRequestBytes uint32 = 1 << 20
)

var (
	// BuildFingerprint is stamped at build time from the supervisor package.
	BuildFingerprint           = buildFingerprintDefault
	supervisorExecutablePath   = os.Executable
	supervisorCommand          = exec.Command
	errWorkerExitedBeforeReady = errors.New("daemon worker exited before readiness")
	errSupervisorStopped       = errors.New("daemon supervisor stopped")
	errSupervisorSocketEmpty   = errors.New("requires a socket path")
	errSupervisorInvalidPID    = errors.New("the supervisor returned an invalid process ID")
)

const (
	workerSpawnLabelReload = "reload"
	workerSpawnLabelRebind = "rebind"
)

// ListenerSpec describes one inherited listener passed to a replacement worker.
type ListenerSpec struct {
	Name    string `json:"name"`
	Network string `json:"network"`
	Addr    string `json:"addr"`
	FD      int    `json:"fd"`
}

// Status reports the supervisor identity returned over the control socket.
type Status struct {
	Fingerprint string
	PID         int
}

type controlRequest struct {
	Operation      string         `json:"operation"`
	ExecutablePath string         `json:"executable_path,omitempty"`
	Arguments      []string       `json:"arguments,omitempty"`
	Environment    []string       `json:"environment,omitempty"`
	Listeners      []ListenerSpec `json:"listeners,omitempty"`
	ReadyFD        int            `json:"ready_fd,omitempty"`
	// PID is the replacement worker an abort request stops.
	PID int `json:"pid,omitempty"`
}

// abortRequest asks the supervisor loop to stop the replacement worker with
// the given pid. The loop sends the outcome on done.
type abortRequest struct {
	pid  int
	done chan error
}

type controlResponse struct {
	PID         int    `json:"pid,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Error       string `json:"error,omitempty"`
}

type workerHandle struct {
	cmd    *exec.Cmd
	waitCh <-chan error
}

type workerSpawnRequest struct {
	operation      string
	label          string
	socketPath     string
	executablePath string
	listeners      []ListenerSpec
	readyFD        int
	environment    []string
	files          []*os.File
}

// CompiledFingerprint returns the build-stamped supervisor fingerprint.
func CompiledFingerprint() string {
	fingerprint := strings.TrimSpace(BuildFingerprint)
	if fingerprint == "" {
		return buildFingerprintDefault
	}

	return fingerprint
}

// SocketPath returns the supervisor control socket path for one runtime dir.
func SocketPath(runtimeDir string) string {
	return filepath.Join(runtimeDir, "daemon.supervisor.sock")
}

// SuperviseContext runs the launchd-owned supervisor loop for Clyde's daemon
// worker and honors ctx cancellation.
func SuperviseContext(ctx context.Context, log *slog.Logger, runtimeDir string) error {
	if strings.TrimSpace(runtimeDir) == "" {
		return fmt.Errorf("daemon supervisor runtime dir is empty")
	}

	executablePath, err := supervisorExecutablePath()
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.supervisor.executable_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("resolve daemon supervisor executable: %w", err)
	}

	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.supervisor.ready_pipe_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("create daemon worker readiness pipe: %w", err)
	}

	defer func() { _ = readyRead.Close() }()
	defer func() { _ = readyWrite.Close() }()

	socketPath := SocketPath(runtimeDir)
	_ = os.Remove(socketPath)
	controlListener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.supervisor.reload_socket_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"socket_path",
			socketPath,
			"err",
			err,
		)

		return fmt.Errorf("listen daemon supervisor reload socket %s: %w", socketPath, err)
	}

	defer func() { _ = controlListener.Close() }()
	defer func() { _ = os.Remove(socketPath) }()

	handle, err := startWorker(workerCommand(executablePath, readyWrite, 3, socketPath))
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.supervisor.worker_start_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("start daemon worker: %w", err)
	}

	_ = readyWrite.Close()

	signalCh := make(chan os.Signal, 2)
	signal.Notify(signalCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signalCh)

	log.InfoContext(
		ctx,
		"daemon.supervisor.worker_started",
		"concern",
		"process.daemon.lifecycle",
		"component",
		"daemon",
		"pid",
		handle.cmd.Process.Pid,
		"socket_path",
		socketPath,
		"fingerprint",
		CompiledFingerprint(),
	)

	readyCh := make(chan error, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logSupervisorPanic(
					log,
					"daemon.supervisor.worker_ready_wait",
					fmt.Sprint(recovered),
				)
			}
		}()
		readyCh <- waitForWorkerReady(ctx, readyRead, handle.waitCh)
	}()

	select {
	case sig := <-signalCh:
		log.InfoContext(
			ctx,
			"daemon.supervisor.signal_received",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"signal",
			fmt.Sprint(sig),
			"pid",
			handle.cmd.Process.Pid,
		)
		stopWorker(log, handle.cmd, sig, handle.waitCh)

		return nil
	case err := <-readyCh:
		if err != nil {
			if !errors.Is(err, errWorkerExitedBeforeReady) {
				stopWorker(log, handle.cmd, syscall.SIGTERM, handle.waitCh)
			}

			return err
		}
	case <-ctx.Done():
		stopWorker(log, handle.cmd, syscall.SIGTERM, handle.waitCh)
		return nil
	}

	log.InfoContext(
		ctx,
		"daemon.supervisor.worker_ready",
		"concern",
		"process.daemon.lifecycle",
		"component",
		"daemon",
		"pid",
		handle.cmd.Process.Pid,
	)

	// replacementCh is unbuffered. runSupervisorLoop stores a replacement
	// before handleControl answers the replace request, and a later abort
	// request finds that replacement current.
	replacementCh := make(chan workerHandle)
	abortCh := make(chan abortRequest)
	loopDone := make(chan struct{})
	controlErrCh := make(chan error, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logSupervisorPanic(log, "daemon.supervisor.reload_control", fmt.Sprint(recovered))
			}
		}()
		serveControl(log, controlListener, replacementCh, abortCh, loopDone, controlErrCh)
	}()

	// A control handler that starts a worker after the loop returned stops
	// that worker itself.
	defer close(loopDone)

	return runSupervisorLoop(ctx, log, signalCh, handle, replacementCh, abortCh, controlErrCh)
}

// RequestAbort asks the running supervisor to stop the replacement worker with
// the given pid and to make the worker it replaced current again.
func RequestAbort(ctx context.Context, socketPath string, pid int) error {
	_, err := sendControlRequest(
		ctx,
		strings.TrimSpace(socketPath),
		controlRequest{
			Operation:      controlOperationAbort,
			ExecutablePath: "",
			Arguments:      nil,
			Environment:    nil,
			Listeners:      nil,
			ReadyFD:        0,
			PID:            pid,
		},
		nil,
	)

	return err
}

// RequestReplacement asks the running supervisor to replace its worker process.
func RequestReplacement(
	ctx context.Context,
	socketPath string,
	executablePath string,
	listeners []ListenerSpec,
	readyFD int,
	environment []string,
	files []*os.File,
) (int, error) {
	return requestWorkerSpawn(
		ctx,
		workerSpawnRequest{
			operation:      controlOperationReplace,
			label:          workerSpawnLabelReload,
			socketPath:     socketPath,
			executablePath: executablePath,
			listeners:      listeners,
			readyFD:        readyFD,
			environment:    environment,
			files:          files,
		},
	)
}

// RequestRebind asks the running supervisor to spawn a replacement worker that
// binds its config-driven listeners fresh. The caller passes only the listener
// file descriptors the replacement should inherit (the daemon control socket,
// whose path never changes); every other listener is left for the new worker to
// bind from config. This is the path for a config edit that moves a listener
// address, which a file-descriptor-inheriting reload cannot do.
func RequestRebind(
	ctx context.Context,
	socketPath string,
	executablePath string,
	listeners []ListenerSpec,
	readyFD int,
	environment []string,
	files []*os.File,
) (int, error) {
	return requestWorkerSpawn(
		ctx,
		workerSpawnRequest{
			operation:      controlOperationRebind,
			label:          workerSpawnLabelRebind,
			socketPath:     socketPath,
			executablePath: executablePath,
			listeners:      listeners,
			readyFD:        readyFD,
			environment:    environment,
			files:          files,
		},
	)
}

func requestWorkerSpawn(ctx context.Context, spawn workerSpawnRequest) (int, error) {
	socketPath := strings.TrimSpace(spawn.socketPath)
	if socketPath == "" {
		return 0, fmt.Errorf("the supervisor %s request %w", spawn.label, errSupervisorSocketEmpty)
	}

	specJSON, err := json.Marshal(spawn.listeners)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.supervisor."+spawn.label+"_request.encode_listeners_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return 0, fmt.Errorf(
			"the supervisor client could not encode the inherited listeners: %w",
			err,
		)
	}

	environment := spawn.environment
	if environment == nil {
		environment = os.Environ()
	}

	req := controlRequest{
		Operation:      spawn.operation,
		ExecutablePath: spawn.executablePath,
		Arguments:      []string{spawn.executablePath, "daemon", "worker"},
		Environment: EnvWithOverrides(
			environment,
			EnvReloadChild+"=1",
			EnvInheritedListeners+"="+string(specJSON),
			EnvReadyFD+"="+strconv.Itoa(spawn.readyFD),
		),
		Listeners: spawn.listeners,
		ReadyFD:   spawn.readyFD,
		PID:       0,
	}
	resp, err := sendControlRequest(ctx, socketPath, req, spawn.files)
	if err != nil {
		return 0, err
	}

	if resp.PID <= 0 {
		return 0, fmt.Errorf(
			"%w %d for the %s request",
			errSupervisorInvalidPID,
			resp.PID,
			spawn.label,
		)
	}

	return resp.PID, nil
}

// RequestStatus asks the running supervisor for its fingerprint and pid.
func RequestStatus(ctx context.Context, socketPath string) (Status, error) {
	resp, err := sendControlRequest(
		ctx,
		socketPath,
		controlRequest{
			Operation:      controlOperationStatus,
			ExecutablePath: "",
			Arguments:      nil,
			Environment:    nil,
			Listeners:      nil,
			ReadyFD:        0,
			PID:            0,
		},
		nil,
	)
	if err != nil {
		return Status{}, err
	}

	return Status{
		Fingerprint: strings.TrimSpace(resp.Fingerprint),
		PID:         resp.PID,
	}, nil
}

// EnvWithOverrides removes prior values for overridden keys and appends overrides.
func EnvWithOverrides(base []string, overrides ...string) []string {
	remove := make(map[string]bool, len(overrides))
	for _, override := range overrides {
		key, ok := envKey(override)
		if !ok {
			continue
		}

		remove[key] = true
	}

	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, ok := envKey(entry)
		if !ok {
			out = append(out, entry)
			continue
		}

		if remove[key] {
			continue
		}

		out = append(out, entry)
	}

	out = append(out, overrides...)

	return out
}

func runSupervisorLoop(
	ctx context.Context,
	log *slog.Logger,
	signalCh <-chan os.Signal,
	handle workerHandle,
	replacementCh <-chan workerHandle,
	abortCh <-chan abortRequest,
	controlErrCh <-chan error,
) error {
	current := handle
	// superseded lists the workers that a replacement took over from. A
	// superseded worker exits after its drain, or stays in service when its
	// replacement never became ready.
	var superseded []workerHandle
	defer func() {
		for _, worker := range superseded {
			stopWorker(log, worker.cmd, syscall.SIGTERM, worker.waitCh)
		}
	}()

	for {
		select {
		case sig := <-signalCh:
			log.DebugContext(
				ctx,
				"daemon.supervisor.signal_received",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"signal",
				fmt.Sprint(sig),
				"pid",
				current.cmd.Process.Pid,
			)
			stopWorker(log, current.cmd, sig, current.waitCh)

			return nil
		case replacement := <-replacementCh:
			superseded = append(runningWorkers(log, superseded), current)
			current = replacement
			log.DebugContext(
				ctx,
				"daemon.supervisor.worker_replaced",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"pid",
				current.cmd.Process.Pid,
			)
		case request := <-abortCh:
			superseded = runningWorkers(log, superseded)
			if current.cmd.Process.Pid != request.pid || len(superseded) == 0 {
				request.done <- fmt.Errorf(
					"worker %d is not a replacement with a running predecessor",
					request.pid,
				)
				continue
			}

			aborted := current
			current = superseded[len(superseded)-1]
			superseded = superseded[:len(superseded)-1]
			log.WarnContext(
				ctx,
				"daemon.supervisor.replacement_aborted",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"pid",
				aborted.cmd.Process.Pid,
				"restored_pid",
				current.cmd.Process.Pid,
			)
			stopWorker(log, aborted.cmd, syscall.SIGTERM, aborted.waitCh)
			request.done <- nil
		case err := <-current.waitCh:
			return workerExitError(err)
		case err := <-controlErrCh:
			return err
		case <-ctx.Done():
			stopWorker(log, current.cmd, syscall.SIGTERM, current.waitCh)
			return nil
		}
	}
}

func runningWorkers(log *slog.Logger, workers []workerHandle) []workerHandle {
	running := make([]workerHandle, 0, len(workers))
	exitedWithError := 0
	var lastErr error

	for _, worker := range workers {
		select {
		case err := <-worker.waitCh:
			if err != nil {
				exitedWithError++
				lastErr = err
			}
		default:
			running = append(running, worker)
		}
	}

	if exitedWithError > 0 {
		log.Info(
			"daemon.supervisor.superseded_workers_exited",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"count",
			exitedWithError,
			"last_err",
			lastErr,
		)
	}

	return running
}

func workerCommand(
	executablePath string,
	readyWrite *os.File,
	readyFD int,
	supervisorSocketPath string,
) *exec.Cmd {
	cmd := supervisorCommand(executablePath, "daemon", "worker")
	// Leave cmd.Stdout and cmd.Stderr unset so the child inherits the
	// supervisor's stdio. The supervisor's stdio is routed to the launchd
	// log via the plist, so worker panics and runtime fatal writes land
	// there until the worker's own RedirectWorkerStdio takes over fd 1
	// and fd 2 (CLYDE-XXX worker stdio capture).
	cmd.ExtraFiles = []*os.File{readyWrite}
	cmd.Env = EnvWithOverrides(
		os.Environ(),
		EnvReloadChild+"=",
		EnvInheritedListeners+"=",
		EnvReadyFD+"="+strconv.Itoa(readyFD),
		EnvSupervisorSocket+"="+supervisorSocketPath,
	)

	return cmd
}

func startWorker(cmd *exec.Cmd) (workerHandle, error) {
	if err := cmd.Start(); err != nil {
		slog.Warn(
			"daemon.supervisor.worker_start_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return workerHandle{}, fmt.Errorf("start daemon worker: %w", err)
	}

	waitCh := make(chan error, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logSupervisorPanic(
					slog.Default(),
					"daemon.supervisor.worker_wait",
					fmt.Sprint(recovered),
				)
			}
		}()
		waitCh <- cmd.Wait()
	}()

	return workerHandle{cmd: cmd, waitCh: waitCh}, nil
}

func waitForWorkerReady(ctx context.Context, ready io.Reader, waitCh <-chan error) error {
	deadlineCtx, cancel := context.WithTimeout(ctx, workerReadyTimeout)
	defer cancel()
	readyCh := make(chan error, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logSupervisorPanic(
					slog.Default(),
					"daemon.supervisor.ready_read",
					fmt.Sprint(recovered),
				)
			}
		}()
		data, err := io.ReadAll(ready)
		if err != nil {
			readyCh <- err
			return
		}

		if string(data) != "ready\n" {
			readyCh <- fmt.Errorf("daemon worker readiness failed: %q", string(data))
			return
		}

		readyCh <- nil
	}()

	select {
	case err := <-readyCh:
		return err
	case err := <-waitCh:
		slog.WarnContext(
			ctx,
			"daemon.supervisor.worker_exited_before_ready",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return fmt.Errorf("%w: %w", errWorkerExitedBeforeReady, workerExitError(err))
	case <-deadlineCtx.Done():
		slog.WarnContext(
			ctx,
			"daemon.supervisor.worker_ready_timeout",
			"concern",
			"process.daemon.lifecycle",
			"err",
			deadlineCtx.Err(),
		)

		return fmt.Errorf("daemon worker did not become ready: %w", deadlineCtx.Err())
	}
}

func stopWorker(log *slog.Logger, cmd *exec.Cmd, sig os.Signal, waitCh <-chan error) {
	if cmd == nil || cmd.Process == nil {
		return
	}

	if err := cmd.Process.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
		log.Warn(
			"daemon.supervisor.worker_signal_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"pid",
			cmd.Process.Pid,
			"signal",
			fmt.Sprint(sig),
			"err",
			err,
		)
	}

	select {
	case err := <-waitCh:
		if err != nil {
			log.Info(
				"daemon.supervisor.worker_stopped",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"pid",
				cmd.Process.Pid,
				"err",
				err,
			)
		}
	case <-time.After(workerStopTimeout):
		log.Warn(
			"daemon.supervisor.worker_stop_timeout",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"pid",
			cmd.Process.Pid,
		)
		_ = cmd.Process.Kill()
		if err := <-waitCh; err != nil {
			log.Info(
				"daemon.supervisor.worker_killed",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"pid",
				cmd.Process.Pid,
				"err",
				err,
			)
		}
	}
}

func workerExitError(err error) error {
	if err == nil {
		return fmt.Errorf("daemon worker exited")
	}

	slog.Warn("daemon.supervisor.worker_exited", "concern", "process.daemon.lifecycle", "err", err)

	return fmt.Errorf("daemon worker exited: %w", err)
}

func serveControl(
	log *slog.Logger,
	listener *net.UnixListener,
	replacementCh chan<- workerHandle,
	abortCh chan<- abortRequest,
	loopDone <-chan struct{},
	errCh chan<- error,
) {
	supervisorSocketPath := listener.Addr().String()

	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}

			errCh <- fmt.Errorf("accept supervisor reload control: %w", err)

			return
		}

		go func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					logSupervisorPanic(
						log,
						"daemon.supervisor.reload_request",
						fmt.Sprint(recovered),
					)
				}
			}()
			handleControl(log, conn, replacementCh, abortCh, loopDone, supervisorSocketPath)
		}()
	}
}

func handleControl(
	log *slog.Logger,
	conn *net.UnixConn,
	replacementCh chan<- workerHandle,
	abortCh chan<- abortRequest,
	loopDone <-chan struct{},
	supervisorSocketPath string,
) {
	defer func() { _ = conn.Close() }()
	req, files, err := readControlRequest(conn)
	if err != nil {
		writeControlError(conn, err)
		return
	}
	defer closeFiles(files)

	switch req.Operation {
	case controlOperationStatus:
		resp := controlResponse{
			PID:         os.Getpid(),
			Fingerprint: CompiledFingerprint(),
			Error:       "",
		}
		if err := json.NewEncoder(conn).Encode(resp); err != nil {
			log.Warn(
				"daemon.supervisor.status_response_failed",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"err",
				err,
			)
		}

		return
	case controlOperationAbort:
		request := abortRequest{pid: req.PID, done: make(chan error, 1)}
		select {
		case abortCh <- request:
		case <-loopDone:
			writeControlError(conn, errSupervisorStopped)
			return
		}

		if err := <-request.done; err != nil {
			writeControlError(conn, err)
			return
		}

		resp := controlResponse{PID: req.PID, Fingerprint: "", Error: ""}
		if err := json.NewEncoder(conn).Encode(resp); err != nil {
			log.Warn(
				"daemon.supervisor.abort_response_failed",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"pid",
				req.PID,
				"err",
				err,
			)
		}

		return
	case controlOperationReplace, controlOperationRebind:
	default:
		writeControlError(conn, fmt.Errorf("unsupported supervisor operation %q", req.Operation))
		return
	}

	if len(req.Arguments) < 1 {
		writeControlError(conn, fmt.Errorf("supervisor reload request missing arguments"))
		return
	}

	env, err := replacementWorkerEnvironment(req, supervisorSocketPath)
	if err != nil {
		writeControlError(conn, err)
		return
	}

	cmd := supervisorCommand(req.ExecutablePath, req.Arguments[1:]...)
	cmd.Args = append([]string{}, req.Arguments...)
	// Leave cmd.Stdout and cmd.Stderr unset so the replacement worker
	// inherits the supervisor's stdio and any pre-redirect crash output
	// reaches the launchd log instead of being discarded.
	cmd.Env = env
	cmd.ExtraFiles = append([]*os.File{}, files...)
	handle, err := startWorker(cmd)
	if err != nil {
		writeControlError(conn, fmt.Errorf("start replacement daemon worker: %w", err))
		return
	}

	select {
	case replacementCh <- handle:
	case <-loopDone:
		stopWorker(log, handle.cmd, syscall.SIGTERM, handle.waitCh)
		writeControlError(conn, errSupervisorStopped)

		return
	}

	log.Info(
		"daemon.supervisor.reload_replacement_started",
		"concern",
		"process.daemon.lifecycle",
		"component",
		"daemon",
		"pid",
		handle.cmd.Process.Pid,
	)
	resp := controlResponse{
		PID:         handle.cmd.Process.Pid,
		Fingerprint: "",
		Error:       "",
	}
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		log.Warn(
			"daemon.supervisor.reload_response_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"pid",
			handle.cmd.Process.Pid,
			"err",
			err,
		)
	}
}

func replacementWorkerEnvironment(
	req controlRequest,
	supervisorSocketPath string,
) ([]string, error) {
	specJSON, err := json.Marshal(req.Listeners)
	if err != nil {
		slog.Warn(
			"daemon.supervisor.reload_request.encode_listeners_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return nil, fmt.Errorf("encode supervisor reload listener specs: %w", err)
	}

	return EnvWithOverrides(
		req.Environment,
		EnvReloadChild+"=1",
		EnvInheritedListeners+"="+string(specJSON),
		EnvReadyFD+"="+strconv.Itoa(req.ReadyFD),
		EnvSupervisorSocket+"="+supervisorSocketPath,
	), nil
}

func envKey(entry string) (string, bool) {
	index := strings.IndexByte(entry, '=')
	if index <= 0 {
		return "", false
	}

	return entry[:index], true
}

func closeFiles(files []*os.File) {
	for _, file := range files {
		if file != nil {
			_ = file.Close()
		}
	}
}

func logSupervisorPanic(log *slog.Logger, event string, recovered string) {
	log.Warn(
		event,
		"concern",
		"process.daemon.lifecycle",
		"component",
		"daemon",
		"panic",
		recovered,
	)
}
