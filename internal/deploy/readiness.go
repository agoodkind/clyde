package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

const (
	defaultReadinessTimeout  = 15 * time.Second
	defaultReadinessInterval = 250 * time.Millisecond
	readinessProbeTimeout    = 2 * time.Second
	maxServiceStatusSnippet  = 600
	maxReadinessErrorParts   = 3
)

var errDaemonNotReady = errors.New("daemon did not become ready")

// ReadinessSnapshot reports one live probe of the Clyde supervisor and daemon
// RPC endpoints after a service install, restart, or reload.
type ReadinessSnapshot struct {
	SupervisorResponding  bool
	SupervisorFingerprint string
	SupervisorError       string
	DaemonResponding      bool
	DaemonError           string
}

// ReadinessProbe checks whether the Clyde supervisor socket and daemon gRPC
// endpoint are currently responding.
type ReadinessProbe func(ctx context.Context) ReadinessSnapshot

func (executor *executor) expectedFingerprint() string {
	if executor.compiledFingerprint == nil {
		return ""
	}

	return strings.TrimSpace(executor.compiledFingerprint())
}

func (executor *executor) waitForReady(
	ctx context.Context,
	step string,
	expectedFingerprint string,
	serviceStatus string,
) error {
	if executor.readinessProbe == nil {
		return nil
	}

	nowFn := executor.now
	if nowFn == nil {
		nowFn = time.Now
	}

	waitFn := executor.wait
	if waitFn == nil {
		waitFn = waitWithContext
	}

	timeout := executor.readinessTimeout
	if timeout <= 0 {
		timeout = defaultReadinessTimeout
	}

	interval := executor.readinessInterval
	if interval <= 0 {
		interval = defaultReadinessInterval
	}

	deadline := nowFn().Add(timeout)
	var lastSnapshot ReadinessSnapshot

	for attempt := 1; ; attempt++ {
		probeCtx, cancel := context.WithTimeout(ctx, readinessProbeTimeout)
		lastSnapshot = executor.readinessProbe(probeCtx)
		cancel()

		if snapshotReady(lastSnapshot, expectedFingerprint) {
			executor.logger.event(
				step+".ready",
				field{Key: "attempts", Value: strconv.Itoa(attempt)},
				field{Key: "supervisor_fingerprint", Value: lastSnapshot.SupervisorFingerprint},
			)

			return nil
		}

		remaining := deadline.Sub(nowFn())
		if remaining <= 0 {
			break
		}

		delay := min(interval, remaining)
		if err := waitFn(ctx, delay); err != nil {
			slog.WarnContext(ctx, "deploy.readiness.wait_cancelled", "step", step, "err", err)

			return fmt.Errorf("%s readiness wait interrupted: %w", step, err)
		}
	}

	details := formatReadinessDetails(expectedFingerprint, lastSnapshot, serviceStatus)
	err := fmt.Errorf("%s: %w (%s)", step, errDaemonNotReady, details)
	executor.logger.event(
		step+".not_ready",
		field{Key: fieldKeyErr, Value: err.Error()},
	)
	slog.WarnContext(
		ctx,
		"deploy.readiness.failed",
		"step",
		step,
		"supervisor_responding",
		lastSnapshot.SupervisorResponding,
		"supervisor_fingerprint",
		lastSnapshot.SupervisorFingerprint,
		"daemon_responding",
		lastSnapshot.DaemonResponding,
		"err",
		err,
	)

	return err
}

func snapshotReady(snapshot ReadinessSnapshot, expectedFingerprint string) bool {
	if !snapshot.SupervisorResponding || !snapshot.DaemonResponding {
		return false
	}

	if expectedFingerprint != "" && snapshot.SupervisorFingerprint != expectedFingerprint {
		return false
	}

	return true
}

func formatReadinessDetails(
	expectedFingerprint string,
	snapshot ReadinessSnapshot,
	serviceStatus string,
) string {
	parts := make([]string, 0, maxReadinessErrorParts)
	switch {
	case !snapshot.SupervisorResponding && snapshot.SupervisorError != "":
		parts = append(parts, "supervisor: "+snapshot.SupervisorError)
	case !snapshot.SupervisorResponding:
		parts = append(parts, "supervisor: not responding")
	case expectedFingerprint != "" && snapshot.SupervisorFingerprint != expectedFingerprint:
		parts = append(
			parts,
			fmt.Sprintf(
				"supervisor fingerprint = %q, want %q",
				snapshot.SupervisorFingerprint,
				expectedFingerprint,
			),
		)
	}

	switch {
	case !snapshot.DaemonResponding && snapshot.DaemonError != "":
		parts = append(parts, "daemon rpc: "+snapshot.DaemonError)
	case !snapshot.DaemonResponding:
		parts = append(parts, "daemon rpc: not responding")
	}

	if snippet := trimServiceStatus(serviceStatus); snippet != "" {
		parts = append(parts, "service status: "+snippet)
	}

	return strings.Join(parts, "; ")
}

func trimServiceStatus(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= maxServiceStatusSnippet {
		return trimmed
	}

	return trimmed[:maxServiceStatusSnippet] + "..."
}

func waitWithContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		slog.WarnContext(ctx, "deploy.readiness.wait_done", "err", ctx.Err())

		return fmt.Errorf("wait for daemon readiness: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}
