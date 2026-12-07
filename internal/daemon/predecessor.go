package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	"goodkind.io/clyde/internal/daemonsupervisor"
)

const (
	predecessorExitMaxWait  = 75 * time.Second
	predecessorPollInterval = time.Second
)

type predecessorProbe struct {
	supervisorPID func(context.Context) (pid int, supervised bool, err error)
	children      func(pid int) ([]int, error)
	selfPID       int
	ticks         <-chan time.Time
	deadline      <-chan time.Time
}

func awaitPredecessorExit(ctx context.Context, log *slog.Logger, probe predecessorProbe) bool {
	for {
		if predecessorExited(ctx, log, probe) {
			return true
		}

		select {
		case <-ctx.Done():
			return false
		case <-probe.deadline:
			log.WarnContext(
				ctx,
				"daemon.predecessor_exit_timeout",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"self_pid",
				probe.selfPID,
			)

			return false
		case <-probe.ticks:
		}
	}
}

func predecessorExited(ctx context.Context, log *slog.Logger, probe predecessorProbe) bool {
	supervisorPID, supervised, err := probe.supervisorPID(ctx)
	if err != nil {
		log.DebugContext(ctx, "daemon.predecessor_supervisor_unavailable", "err", err)

		return false
	}

	if !supervised {
		return true
	}

	if supervisorPID <= 0 {
		log.WarnContext(
			ctx,
			"daemon.predecessor_supervisor_pid_invalid",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"supervisor_pid",
			supervisorPID,
		)

		return false
	}

	children, err := probe.children(supervisorPID)
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.predecessor_query_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"supervisor_pid",
			supervisorPID,
			"err",
			err,
		)

		return false
	}

	if children == nil {
		log.WarnContext(
			ctx,
			"daemon.predecessor_check_unsupported",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"supervisor_pid",
			supervisorPID,
		)

		return true
	}

	return slices.Equal(children, []int{probe.selfPID})
}

func awaitSupervisedPredecessorExit(
	ctx context.Context,
	log *slog.Logger,
	deadline <-chan time.Time,
) bool {
	ticker := time.NewTicker(predecessorPollInterval)
	defer ticker.Stop()

	probe := predecessorProbe{
		supervisorPID: func(queryContext context.Context) (int, bool, error) {
			return supervisorProcessID(queryContext, log)
		},
		children: func(pid int) ([]int, error) {
			return childProcessIDs(ctx, pid)
		},
		selfPID:  os.Getpid(),
		ticks:    ticker.C,
		deadline: deadline,
	}

	return awaitPredecessorExit(ctx, log, probe)
}

func supervisorProcessID(ctx context.Context, log *slog.Logger) (int, bool, error) {
	socket := os.Getenv(daemonsupervisor.EnvSupervisorSocket)
	if socket == "" {
		return 0, false, nil
	}

	status, err := daemonsupervisor.RequestStatus(ctx, socket)
	if err != nil {
		if ctx.Err() == nil {
			log.WarnContext(
				ctx,
				"daemon.predecessor_supervisor_query_failed",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"socket",
				socket,
				"err",
				err,
			)
		}

		return 0, true, fmt.Errorf("request supervisor status from %s: %w", socket, err)
	}

	return status.PID, true, nil
}
