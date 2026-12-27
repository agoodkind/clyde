package clitransport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"goodkind.io/clyde/internal/livetrack"
)

const (
	stderrBufferLimit   = 16 * 1024
	processKillGrace    = 2 * time.Second
	supervisorComponent = "adapter.clitransport"
	supervisorConcern   = "adapter.providers.cli"
	processSessionKind  = "adapter.cli.process"
)

var (
	errMissingBinary   = errors.New("clitransport: process binary is required")
	errSupervisorNil   = errors.New("clitransport: supervisor is nil")
	errSupervisorPanic = errors.New("clitransport: supervisor goroutine panic")
)

// ProcessMeta records livetrack metadata for one supervised CLI worker process.
type ProcessMeta struct {
	Provider string
	Binary   string
	PID      int
}

// IsLivetrackMeta satisfies the livetrack.Meta constraint.
//
// The marker method allows ProcessMeta to parameterize livetrack.Registry.
//
// Example metadata value:
//
//	ProcessMeta{Provider: "antigravity", Binary: "agy", PID: 4242}
//
// Results:
//   - none: compile-time interface marker with no runtime side effects.
func (ProcessMeta) IsLivetrackMeta() {}

// ProcessSpec describes one CLI child process to launch under supervision.
type ProcessSpec struct {
	Provider string
	Binary   string
	Args     []string
	Env      []string
	Dir      string
}

// Supervisor launches and tracks long-lived provider CLI child processes
// through a livetrack.Group so daemon reloads and shutdowns terminate them.
type Supervisor struct {
	registry *livetrack.Registry[ProcessMeta]
	bridges  *livetrack.Registry[BridgeMeta]
	log      *slog.Logger
}

// NewSupervisor constructs a CLI process supervisor attached to group.
//
// When group is nil, a local livetrack.Group is created for standalone tests.
//
// Results:
//   - supervisor: Supervisor ready to spawn tracked CLI worker processes.
func NewSupervisor(group *livetrack.Group, log *slog.Logger) *Supervisor {
	if log == nil {
		log = slog.Default()
	}

	if group == nil {
		group = livetrack.NewGroup(livetrack.GroupOptions{Log: log})
	}

	reg := livetrack.Attach(
		group,
		livetrack.MemberSpec{
			Phase:         livetrack.PhaseWorkers,
			QuietRelevant: false,
			CancelNoWait:  false,
			SkipIdleGrace: false,
		},
		livetrack.Options[ProcessMeta]{
			Component:     supervisorComponent,
			Concern:       supervisorConcern,
			Log:           log,
			PollEvery:     0,
			CloserGrace:   processKillGrace,
			ParallelClose: true,
			Now:           nil,
		},
	)

	return &Supervisor{
		registry: reg,
		bridges:  attachBridgeRegistry(group, log),
		log:      log,
	}
}

// ManagedProcess owns one running CLI child process, its stdio pipes, and its
// livetrack session handle.
type ManagedProcess struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	stderr   *boundedBuffer
	registry *livetrack.Registry[ProcessMeta]
	session  *livetrack.Session[ProcessMeta]
	log      *slog.Logger

	done      chan struct{}
	waitMu    sync.Mutex
	waitErr   error
	closeOnce sync.Once
}

// Spawn starts a child CLI process, attaches stdio pipes, and registers the
// process with livetrack.
//
// If registration fails because the daemon is draining, the child process is
// terminated immediately before returning the error.
//
// Results:
//   - process: ManagedProcess exposing Stdin, Stdout, Done, and Close.
//   - error: invalid spec, spawn failure, or livetrack registration error.
func (s *Supervisor) Spawn(ctx context.Context, spec ProcessSpec) (*ManagedProcess, error) {
	if s == nil {
		return nil, errSupervisorNil
	}

	if spec.Binary == "" {
		return nil, errMissingBinary
	}

	// Child lifetime is managed by livetrack and explicit Close, not a single
	// request context.
	workerCtx := context.WithoutCancel(ctx)
	// #nosec G204
	cmd := exec.CommandContext(workerCtx, spec.Binary, spec.Args...)
	cmd.Dir = spec.Dir
	if len(spec.Env) > 0 {
		cmd.Env = append(os.Environ(), spec.Env...)
	}

	stdin, stdout, err := s.openProcessPipes(cmd, spec.Binary)
	if err != nil {
		return nil, err
	}

	stderrBuf := newBoundedBuffer(stderrBufferLimit)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		s.log.Warn("clitransport.process.start_failed", "binary", spec.Binary, "err", err)

		return nil, fmt.Errorf("start CLI %q: %w", spec.Binary, err)
	}

	proc := &ManagedProcess{
		cmd:       cmd,
		stdin:     stdin,
		stdout:    stdout,
		stderr:    stderrBuf,
		registry:  s.registry,
		session:   nil,
		log:       s.log,
		done:      make(chan struct{}),
		waitMu:    sync.Mutex{},
		waitErr:   nil,
		closeOnce: sync.Once{},
	}

	meta := ProcessMeta{
		Provider: spec.Provider,
		Binary:   spec.Binary,
		PID:      cmd.Process.Pid,
	}
	session, regErr := s.registry.Register(ctx, processSessionKind, meta, proc)
	if regErr != nil {
		_ = proc.terminateProcess()
		_ = cmd.Wait()
		s.log.Warn(
			"clitransport.process.register_failed",
			"provider",
			spec.Provider,
			"binary",
			spec.Binary,
			"err",
			regErr,
		)

		return nil, fmt.Errorf("register CLI process in livetrack: %w", regErr)
	}

	proc.session = session
	s.log.Info(
		"clitransport.process.spawned",
		"provider",
		spec.Provider,
		"binary",
		spec.Binary,
		"pid",
		cmd.Process.Pid,
	)

	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				proc.log.Error(
					"clitransport.process.wait_panic",
					"err",
					fmt.Errorf("%w: %v", errSupervisorPanic, recovered),
				)
			}
		}()

		proc.waitLoop(workerCtx)
	}()

	return proc, nil
}

// Stdin returns the writable stdin pipe for the child CLI process.
//
// Callers write JSON-RPC messages to this writer.
//
// Results:
//   - writer: stdin pipe connected to the child process.
func (p *ManagedProcess) Stdin() io.WriteCloser { return p.stdin }

// Stdout returns the readable stdout pipe for the child CLI process.
//
// Callers read JSON-RPC responses and notifications from this reader.
//
// Results:
//   - reader: stdout pipe connected to the child process.
func (p *ManagedProcess) Stdout() io.ReadCloser { return p.stdout }

// Done closes when the child process exits and Wait completes.
//
// Callers select on Done to detect unexpected worker crashes.
//
// Results:
//   - done: read-only channel closed after process exit.
func (p *ManagedProcess) Done() <-chan struct{} { return p.done }

// WaitErr returns the exit error recorded after Done closes.
//
// Results:
//   - error: nil on clean exit, or the process exit error.
func (p *ManagedProcess) WaitErr() error {
	p.waitMu.Lock()
	defer p.waitMu.Unlock()

	return p.waitErr
}

// StderrTail returns the captured bounded stderr diagnostic bytes.
//
// Results:
//   - text: most recent stderr output up to 16 KiB.
func (p *ManagedProcess) StderrTail() string {
	return p.stderr.String()
}

// Touch records activity on the process livetrack session.
//
// Active streaming calls update this timestamp so idle-grace drains wait.
//
// Results:
//   - none: updates the livetrack session activity timestamp.
func (p *ManagedProcess) Touch() {
	if p != nil && p.session != nil {
		p.session.Touch()
	}
}

// Close satisfies livetrack.Closer and terminates the child process cleanly.
//
// It closes stdin, sends SIGTERM, waits briefly for exit, and falls back to
// SIGKILL if the process does not terminate in time.
//
// Results:
//   - error: nil when the process exited cleanly or was terminated.
func (p *ManagedProcess) Close(reason string) error {
	if p == nil {
		return nil
	}

	var closeErr error
	p.closeOnce.Do(func() {
		_ = p.stdin.Close()
		closeErr = p.terminateProcess()

		select {
		case <-p.done:
		case <-time.After(processKillGrace):
			if p.cmd != nil && p.cmd.Process != nil {
				_ = p.cmd.Process.Kill()
			}

			<-p.done
		}
	})

	return closeErr
}

func (s *Supervisor) openProcessPipes(
	cmd *exec.Cmd,
	binary string,
) (io.WriteCloser, io.ReadCloser, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.log.Warn("clitransport.process.stdin_pipe_failed", "binary", binary, "err", err)

		return nil, nil, fmt.Errorf("open CLI stdin pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		s.log.Warn("clitransport.process.stdout_pipe_failed", "binary", binary, "err", err)

		return nil, nil, fmt.Errorf("open CLI stdout pipe: %w", err)
	}

	return stdin, stdout, nil
}

func (p *ManagedProcess) waitLoop(ctx context.Context) {
	err := p.cmd.Wait()
	p.waitMu.Lock()
	p.waitErr = err
	p.waitMu.Unlock()

	if p.registry != nil && p.session != nil {
		p.registry.Release(ctx, p.session, "clitransport.process.exited")
	}

	close(p.done)
}

func (p *ManagedProcess) terminateProcess() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}

	err := p.cmd.Process.Signal(syscall.SIGTERM)
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		p.log.Warn("clitransport.process.signal_failed", "pid", p.cmd.Process.Pid, "err", err)

		return fmt.Errorf("signal CLI process %d: %w", p.cmd.Process.Pid, err)
	}

	return nil
}

type boundedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func newBoundedBuffer(limit int) *boundedBuffer {
	return &boundedBuffer{
		mu:    sync.Mutex{},
		buf:   bytes.Buffer{},
		limit: limit,
	}
}

func (b *boundedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(data) >= b.limit {
		b.buf.Reset()
		_, _ = b.buf.Write(data[len(data)-b.limit:])

		return len(data), nil
	}

	if overflow := b.buf.Len() + len(data) - b.limit; overflow > 0 {
		b.buf.Next(overflow)
	}

	_, _ = b.buf.Write(data)

	return len(data), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}
