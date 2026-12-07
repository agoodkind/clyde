// Command reset-service-manager records native installer commands without
// contacting launchd or systemd. It can start only a binary inside its temp root.
package main

import (
	"bytes"
	"context"
	"encoding/xml"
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

	"goodkind.io/clyde/internal/daemonsupervisor"
)

type oldDaemonRole string

const (
	oldDaemonSupervisor   oldDaemonRole = "run"
	oldDaemonWorker       oldDaemonRole = "worker"
	launchdPlistArguments               = 3
)

var (
	errOldDaemonRole  = errors.New("unexpected old daemon role")
	errOldWorkerReady = errors.New("open old worker readiness descriptor")
)

func main() {
	if err := run(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	root := os.Getenv("CLYDE_RESET_TEST_ROOT")
	if filepath.Dir(root) != "/tmp" || !strings.HasPrefix(filepath.Base(root), "clyde-reset-") {
		return errors.New("fixture root is not isolated")
	}

	if len(os.Args) == 3 && os.Args[1] == "daemon" {
		return runOldDaemon(root, oldDaemonRole(os.Args[2]))
	}

	command := filepath.Base(os.Args[0])
	args := os.Args[1:]
	if command == "systemctl" && len(args) > 0 && args[0] == "--user" {
		args = args[1:]
	}

	if len(args) == 0 {
		return errors.New("missing fixture command")
	}

	fixture, err := os.OpenRoot(root)
	if err != nil {
		slog.Error("reset_fixture.command_root.failed", "err", err)

		return fmt.Errorf("open service command fixture root: %w", err)
	}

	defer func() {
		if err := fixture.Close(); err != nil {
			slog.Error("reset_fixture.command_root.close_failed", "err", err)
		}
	}()
	if err := recordServiceCommand(fixture, command, args); err != nil {
		return err
	}

	action := args[0]
	switch action {
	case "print", "status":
		status := "fixture old registration"
		if _, err := fixture.Stat("installed"); err == nil {
			status = "fixture daemon is running"
		}

		_, _ = fmt.Fprintln(os.Stdout, status)

		return nil
	case "show":
		_, _ = fmt.Fprintln(os.Stdout, "loaded")

		return nil
	case "bootout":
		if len(args) == launchdPlistArguments {
			return nil
		}

		return removeFixtureService(root)
	case "stop":
		return removeFixtureService(root)
	case "disable", "daemon-reload", "enable":
		return nil
	case "bootstrap", "restart":
		if err := checkData(root, false); err != nil {
			return err
		}
		path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "systemd", "user", "clyde-daemon.service")
		if action == "bootstrap" {
			path = args[2]
		}
		return startInstalledDaemon(root, path)
	default:
		return fmt.Errorf("unexpected service manager command %q", action)
	}
}

func recordServiceCommand(fixture *os.Root, command string, args []string) error {
	file, err := fixture.OpenFile("commands", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		slog.Error("reset_fixture.command_log.open_failed", "err", err)

		return fmt.Errorf("open service command log: %w", err)
	}

	_, writeErr := fmt.Fprintln(file, command, strings.Join(args, " "))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		slog.Error("reset_fixture.command_log.write_failed", "err", err)

		return fmt.Errorf("save service command: %w", err)
	}

	return nil
}

func runOldDaemon(root string, role oldDaemonRole) error {
	switch role {
	case oldDaemonSupervisor:
		return runOldSupervisor(root)
	case oldDaemonWorker:
		return runOldWorker()
	default:
		slog.Error("reset_fixture.role_invalid", "role", role, "err", errOldDaemonRole)

		return fmt.Errorf("%w %q", errOldDaemonRole, role)
	}
}

func runOldSupervisor(root string) error {
	fixture, err := os.OpenRoot(root)
	if err != nil {
		slog.Error("reset_fixture.root_open_failed", "err", err)

		return fmt.Errorf("open old supervisor fixture root: %w", err)
	}

	defer func() {
		if err := fixture.Close(); err != nil {
			slog.Error("reset_fixture.root_close_failed", "err", err)
		}
	}()
	runtimePath := filepath.Join("run", "clyde")
	if err := fixture.MkdirAll(runtimePath, 0o700); err != nil {
		slog.Error("reset_fixture.runtime_create_failed", "err", err)

		return fmt.Errorf("create old supervisor runtime: %w", err)
	}

	err = daemonsupervisor.SuperviseContext(context.Background(), slog.Default(), filepath.Join(root, runtimePath))
	if err != nil {
		slog.Error("reset_fixture.supervisor_failed", "err", err)

		return fmt.Errorf("run old fixture supervisor: %w", err)
	}

	return nil
}

func runOldWorker() error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	readyFD, err := strconv.Atoi(os.Getenv(daemonsupervisor.EnvReadyFD))
	if err != nil {
		slog.Error("reset_fixture.ready_descriptor_failed", "err", err)

		return fmt.Errorf("read old worker readiness descriptor: %w", err)
	}

	ready := os.NewFile(uintptr(readyFD), "ready")
	if ready == nil {
		return errOldWorkerReady
	}

	_, writeErr := ready.WriteString("ready\n")
	if err := errors.Join(writeErr, ready.Close()); err != nil {
		return err
	}

	<-ctx.Done()

	return nil
}

func removeFixtureService(root string) error {
	if err := checkData(root, true); err != nil {
		return err
	}
	if os.Getenv("CLYDE_RESET_TEST_LATE_WORKER") != "1" {
		return nil
	}
	body, err := os.ReadFile(filepath.Join(root, "new-pid"))
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(string(body))
	if err != nil {
		return err
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return err
	}
	socket := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "clyde", "daemon.sock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		connection, err := net.DialTimeout("unix", socket, 100*time.Millisecond)
		if err != nil {
			break
		}
		_ = connection.Close()
		if time.Now().After(deadline) {
			return errors.New("old fixture worker did not release its listener")
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Simulate a reload-spawned worker escaping the pre-removal snapshot. The
	// manager exits immediately afterward, so this worker reparents to init.
	command := exec.Command(filepath.Join(root, "clyde"), "daemon", "worker")
	command.Env = append(os.Environ(), "CLYDE_DAEMON_SUPERVISOR_SOCKET="+filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "clyde", "daemon.supervisor.sock"))
	if err := command.Start(); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "late-pid"), []byte(strconv.Itoa(command.Process.Pid)), 0o600)
}

func checkData(root string, wantPresent bool) error {
	body, err := os.ReadFile(filepath.Join(root, "inventory"))
	if err != nil {
		return err
	}
	for _, path := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if wantPresent && err != nil {
			return fmt.Errorf("data deleted before teardown: %s: %w", path, err)
		}
		if !wantPresent && err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect data at installation: %s: %w", path, err)
		}
		if !wantPresent && bytes.Contains(data, []byte("old incompatible store bytes")) {
			return fmt.Errorf("old data remains at installation: %s", path)
		}
	}
	return nil
}

func startInstalledDaemon(root, servicePath string) error {
	body, err := os.ReadFile(servicePath)
	if err != nil {
		return err
	}
	arguments, environment, err := decodeService(body)
	if err != nil {
		return err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if len(arguments) != 3 || arguments[1] != "daemon" || arguments[2] != "run" || !strings.HasPrefix(arguments[0], resolvedRoot+"/") {
		return errors.New("installer selected an unexpected executable or command")
	}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		if environment[key] != os.Getenv(key) {
			return fmt.Errorf("service did not preserve %s", key)
		}
	}
	command := exec.Command(arguments[0], arguments[1:]...)
	for key, value := range environment {
		command.Env = append(command.Env, key+"="+value)
	}
	log, err := os.Create(filepath.Join(root, "new-daemon.log"))
	if err != nil {
		return err
	}
	command.Stdout, command.Stderr = log, log
	if err := command.Start(); err != nil {
		_ = log.Close()
		return err
	}
	_ = log.Close()
	if err := os.WriteFile(filepath.Join(root, "new-pid"), []byte(strconv.Itoa(command.Process.Pid)), 0o600); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for {
		var dialer net.Dialer
		connection, err := dialer.DialContext(ctx, "unix", filepath.Join(environment["XDG_RUNTIME_DIR"], "clyde", "daemon.sock"))
		if err == nil {
			_ = connection.Close()
			return os.WriteFile(filepath.Join(root, "installed"), []byte("ready"), 0o600)
		}
		select {
		case <-ctx.Done():
			return errors.New("installed fixture daemon did not start")
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func decodeService(body []byte) ([]string, map[string]string, error) {
	environment := make(map[string]string)
	var arguments []string
	if !bytes.HasPrefix(body, []byte("<?xml")) {
		for _, line := range strings.Split(string(body), "\n") {
			if value, found := strings.CutPrefix(line, "ExecStart="); found {
				arguments = strings.Fields(value)
			}
			value, found := strings.CutPrefix(line, "Environment=")
			if !found {
				continue
			}
			if strings.HasPrefix(value, "\"") {
				var err error
				value, err = strconv.Unquote(value)
				if err != nil {
					return nil, nil, err
				}
			}
			key, value, _ := strings.Cut(value, "=")
			environment[key] = strings.ReplaceAll(value, "%%", "%")
		}
		return arguments, environment, nil
	}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	key := ""
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local == "key" {
			if err := decoder.DecodeElement(&key, &start); err != nil {
				return nil, nil, err
			}
		} else if start.Name.Local == "array" && key == "ProgramArguments" {
			var list struct {
				Values []string `xml:"string"`
			}
			if err := decoder.DecodeElement(&list, &start); err != nil {
				return nil, nil, err
			}
			arguments = list.Values
		} else if start.Name.Local == "string" {
			var value string
			if err := decoder.DecodeElement(&value, &start); err != nil {
				return nil, nil, err
			}
			environment[key] = value
		}
	}
	return arguments, environment, nil
}
