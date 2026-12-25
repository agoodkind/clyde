package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strconv"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/daemonsupervisor"
	"goodkind.io/clyde/internal/deploy"
)

// StatusReport is the CLI-facing daemon status snapshot.
type StatusReport struct {
	LaunchdTarget          string
	LaunchdError           string
	SupervisorPID          int
	DaemonSocketPath       string
	DaemonSocketExists     bool
	DaemonResponding       bool
	DaemonError            string
	SupervisorSocketPath   string
	SupervisorSocketExists bool
	SupervisorResponding   bool
	SupervisorError        string
	SupervisorFingerprint  string
	WorkerPIDs             []int
	WorkerError            string
	Runtime                *RuntimeStatus
}

// InspectStatus reports the current supervisor and worker status.
func InspectStatus(ctx context.Context) StatusReport {
	runtimeDir := config.RuntimeDir()
	supervisorSocketPath := daemonsupervisor.SocketPath(runtimeDir)
	daemonAddress := daemonGRPCAddress()
	daemonSocketPath, err := config.DaemonSocketPathFromGRPCAddress(daemonAddress)
	if err != nil {
		daemonSocketPath = config.DaemonSocketPath()
	}

	report := StatusReport{
		LaunchdTarget:          "",
		LaunchdError:           "",
		SupervisorPID:          0,
		DaemonSocketPath:       daemonSocketPath,
		DaemonSocketExists:     socketExists(daemonSocketPath),
		DaemonResponding:       false,
		DaemonError:            "",
		SupervisorSocketPath:   supervisorSocketPath,
		SupervisorSocketExists: socketExists(supervisorSocketPath),
		SupervisorResponding:   false,
		SupervisorError:        "",
		SupervisorFingerprint:  "",
		WorkerPIDs:             nil,
		WorkerError:            "",
		Runtime:                nil,
	}
	status, err := daemonsupervisor.RequestStatus(ctx, supervisorSocketPath)
	if err != nil {
		report.SupervisorError = err.Error()
	} else {
		report.SupervisorResponding = true
		report.SupervisorPID = status.PID
		report.SupervisorFingerprint = status.Fingerprint
	}

	runtimeStatus, err := currentRuntimeStatus(ctx)
	if err != nil {
		report.DaemonError = err.Error()
	} else {
		report.DaemonResponding = true
		report.Runtime = runtimeStatus
	}

	if runtime.GOOS == "darwin" {
		report.LaunchdTarget = "gui/" + strconv.Itoa(os.Getuid()) + "/io.goodkind.clyde.daemon"
	}

	if report.SupervisorPID > 0 {
		workerPIDs, err := childProcessIDs(ctx, report.SupervisorPID)
		if err != nil {
			report.WorkerError = err.Error()
		} else {
			report.WorkerPIDs = workerPIDs
		}
	}

	return report
}

// CompiledSupervisorFingerprint returns the build-stamped supervisor fingerprint.
func CompiledSupervisorFingerprint() string {
	return daemonsupervisor.CompiledFingerprint()
}

// RunningSupervisorFingerprint returns the running supervisor fingerprint.
func RunningSupervisorFingerprint(ctx context.Context) (string, error) {
	socketPath := daemonsupervisor.SocketPath(config.RuntimeDir())
	if !socketExists(socketPath) {
		return "", errNoSupervisorSocket(socketPath)
	}

	status, err := daemonsupervisor.RequestStatus(ctx, socketPath)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.supervisor.status_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"socket_path",
			socketPath,
			"err",
			err,
		)

		return "", fmt.Errorf("request supervisor status: %w", err)
	}

	return status.Fingerprint, nil
}

// ProbeReadiness checks whether both the supervisor control socket and the
// daemon gRPC endpoint are responding.
//
// The deployment readiness gate polls this snapshot after installing,
// restarting, or reloading the service. A healthy snapshot contains:
//
//	deploy.ReadinessSnapshot{
//		SupervisorResponding:  true,
//		SupervisorFingerprint: "53b902a1",
//		DaemonResponding:      true,
//	}
func ProbeReadiness(ctx context.Context) deploy.ReadinessSnapshot {
	supervisorSocketPath := daemonsupervisor.SocketPath(config.RuntimeDir())
	snapshot := deploy.ReadinessSnapshot{
		SupervisorResponding:  false,
		SupervisorFingerprint: "",
		SupervisorError:       "",
		DaemonResponding:      false,
		DaemonError:           "",
	}

	status, err := daemonsupervisor.RequestStatus(ctx, supervisorSocketPath)
	if err != nil {
		snapshot.SupervisorError = err.Error()
	} else {
		snapshot.SupervisorResponding = true
		snapshot.SupervisorFingerprint = status.Fingerprint
	}

	if _, err := currentRuntimeStatus(ctx); err != nil {
		snapshot.DaemonError = err.Error()
	} else {
		snapshot.DaemonResponding = true
	}

	return snapshot
}
