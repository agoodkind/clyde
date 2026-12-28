package clispec

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	daemoncmd "goodkind.io/clyde/internal/cli/daemon"
	daemonsvc "goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/deploy"
)

type daemonFingerprintInput struct {
	Built bool
}

func (daemonFingerprintInput) isClispecInput() {}

type daemonFingerprintPayload struct {
	Built bool
}

func (daemonFingerprintPayload) isClispecPrepared() {}

type daemonFingerprintOutput struct {
	Built       bool   `json:"built"`
	Fingerprint string `json:"fingerprint"`
}

func (daemonFingerprintOutput) isClispecStructuredPayload() {}

type daemonReloadInput struct {
	TimeoutSeconds int
}

func (daemonReloadInput) isClispecInput() {}

type daemonReloadPayload struct {
	Timeout time.Duration
}

func (daemonReloadPayload) isClispecPrepared() {}

type daemonReloadOutput struct {
	Status         string `json:"status"`
	BinaryReloaded bool   `json:"binary_reloaded"`
	ActiveSurfaces int64  `json:"active_surfaces"`
	NewPID         int64  `json:"new_pid"`
}

func (daemonReloadOutput) isClispecStructuredPayload() {}

type daemonDeployInput struct {
	ReloadOnly bool
}

func (daemonDeployInput) isClispecInput() {}

type daemonDeployPayload struct {
	ReloadOnly bool
}

func (daemonDeployPayload) isClispecPrepared() {}

type daemonRunInput struct{}

func (daemonRunInput) isClispecInput() {}

type daemonRunPayload struct{}

func (daemonRunPayload) isClispecPrepared() {}

type daemonWorkerInput struct{}

func (daemonWorkerInput) isClispecInput() {}

type daemonWorkerPayload struct{}

func (daemonWorkerPayload) isClispecPrepared() {}

var daemonGroup = &Group{
	Use:     "daemon",
	Short:   "Manage the background daemon",
	Long:    "Manage the background daemon process and its control-plane commands.",
	Example: "clyde daemon run",
	Parent:  nil,
}

func daemonFingerprintOp() Operation[daemonFingerprintInput, daemonFingerprintPayload] {
	return Operation[daemonFingerprintInput, daemonFingerprintPayload]{
		Name:       Name{Canonical: "daemon_fingerprint", CLIOverride: "fingerprint"},
		Group:      daemonGroup,
		Surfaces:   SurfaceSet{CLI: true, MCP: false},
		outputKind: resultKindValue,
		Short:      "Print the supervisor fingerprint",
		Long:       "Print the supervisor fingerprint, the build identity the supervisor compares across a reload to decide whether the daemon binary changed.",
		Examples:   []string{"clyde daemon fingerprint"},
		Args:       nil,
		Params: []Param[daemonFingerprintInput]{
			BoolParam(
				"built",
				"Print the compiled supervisor fingerprint.",
				false,
				func(in *daemonFingerprintInput, v bool) { in.Built = v },
			),
		},
		New:            func() daemonFingerprintInput { return daemonFingerprintInput{Built: false} },
		Children:       nil,
		MCPTaskSupport: "",
		MCPTaskRun:     nil,
		mcpTaskResult:  nil,
		Prepare: func(in daemonFingerprintInput) (daemonFingerprintPayload, error) {
			return daemonFingerprintPayload(in), nil
		},
		Run: nil,
		runResult: func(ctx context.Context, p daemonFingerprintPayload) (Result, error) {
			if p.Built {
				fingerprint := daemonsvc.CompiledSupervisorFingerprint()

				return valueResult{
					Payload: daemonFingerprintOutput{Built: true, Fingerprint: fingerprint},
					Text:    fingerprint + "\n",
				}, nil
			}

			statusCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			fingerprint, err := daemonsvc.RunningSupervisorFingerprint(statusCtx)
			if err != nil {
				slog.WarnContext(
					ctx,
					"cli.daemon.fingerprint.failed",
					"concern",
					"cli.daemon",
					"component",
					"clispec",
					"err",
					err,
				)

				return nil, fmt.Errorf("daemon fingerprint: %w", err)
			}

			return valueResult{
				Payload: daemonFingerprintOutput{Built: false, Fingerprint: fingerprint},
				Text:    fingerprint + "\n",
			}, nil
		},
	}
}

func daemonReloadOp() Operation[daemonReloadInput, daemonReloadPayload] {
	return Operation[daemonReloadInput, daemonReloadPayload]{
		Name:       Name{Canonical: "daemon_reload", CLIOverride: "reload"},
		Group:      daemonGroup,
		Surfaces:   SurfaceSet{CLI: true, MCP: false},
		outputKind: resultKindValue,
		Short:      "Reload the running daemon without restarting it",
		Long:       "Reload the running daemon in place, handing its live listeners to a supervisor-spawned replacement worker so public traffic keeps flowing across the swap.",
		Examples:   []string{"clyde daemon reload"},
		Args:       nil,
		Params:     nil,
		New: func() daemonReloadInput {
			return daemonReloadInput{
				TimeoutSeconds: int(daemoncmd.ReloadCommandTimeout / time.Second),
			}
		},
		Children:       nil,
		MCPTaskSupport: "",
		MCPTaskRun:     nil,
		mcpTaskResult:  nil,
		Prepare: func(in daemonReloadInput) (daemonReloadPayload, error) {
			return daemonReloadPayload{Timeout: time.Duration(in.TimeoutSeconds) * time.Second}, nil
		},
		Run: nil,
		runResult: func(ctx context.Context, payload daemonReloadPayload) (Result, error) {
			reloadCtx, cancel := context.WithTimeout(ctx, payload.Timeout)
			defer cancel()
			resp, err := daemonsvc.ReloadDaemon(reloadCtx)
			if err != nil {
				return nil, daemoncmd.ReloadCommandError(err)
			}

			status := "unchanged"
			if resp.GetBinaryReloaded() {
				status = "reloaded"
			}

			return valueResult{
				Payload: daemonReloadOutput{
					Status:         status,
					BinaryReloaded: resp.GetBinaryReloaded(),
					ActiveSurfaces: resp.GetActiveSurfaces(),
					NewPID:         resp.GetNewPid(),
				},
				Text: fmt.Sprintf(
					"daemon binary %s: active_surfaces=%d new_pid=%d\n",
					status,
					resp.GetActiveSurfaces(),
					resp.GetNewPid(),
				),
			}, nil
		},
	}
}

func daemonDeployOp() Operation[daemonDeployInput, daemonDeployPayload] {
	return Operation[daemonDeployInput, daemonDeployPayload]{
		Name:       Name{Canonical: "daemon_deploy", CLIOverride: "deploy"},
		Group:      daemonGroup,
		Surfaces:   SurfaceSet{CLI: true, MCP: false},
		outputKind: 0,
		Short:      "Install or refresh the daemon service and reload it safely",
		Long:       "Deploy ensures the daemon service config matches the current binary, installs or refreshes it when needed, and otherwise performs the supervisor-aware reload or restart decision.",
		Examples:   []string{"clyde daemon deploy"},
		Args:       nil,
		Params: []Param[daemonDeployInput]{
			BoolParam(
				"reload_only",
				"Refuse service config changes and only perform the runtime reload-or-restart decision.",
				false,
				func(in *daemonDeployInput, v bool) { in.ReloadOnly = v },
			),
		},
		New:            func() daemonDeployInput { return daemonDeployInput{ReloadOnly: false} },
		Children:       nil,
		MCPTaskSupport: "",
		MCPTaskRun:     nil,
		mcpTaskResult:  nil,
		Prepare: func(in daemonDeployInput) (daemonDeployPayload, error) {
			return daemonDeployPayload(in), nil
		},
		Run: func(ctx context.Context, p daemonDeployPayload, _ Surface, sink ResultSink) error {
			outputSink, ok := sink.(*CLISink)
			if !ok {
				return fmt.Errorf("daemon deploy: cli sink required")
			}

			fingerprints := deploy.Fingerprints{
				Compiled:  daemonsvc.CompiledSupervisorFingerprint,
				Running:   daemonsvc.RunningSupervisorFingerprint,
				Readiness: daemonsvc.ProbeReadiness,
			}
			if !p.ReloadOnly {
				if err := daemonsvc.RunInitialConversationIndex(
					ctx,
					outputSink.out,
					func(completed int, total int) {
						_, _ = fmt.Fprintf(
							outputSink.out,
							"Initial indexing: %d/%d conversations\n",
							completed,
							total,
						)
					},
				); err != nil {
					slog.WarnContext(
						ctx,
						"cli.daemon.deploy.initial_index_failed",
						"concern",
						"cli.daemon",
						"component",
						"clispec",
						"err",
						err,
					)

					return fmt.Errorf("daemon deploy: initial conversation index: %w", err)
				}
			}

			if err := deploy.RunFromEnv(
				ctx,
				os.LookupEnv,
				p.ReloadOnly,
				outputSink.out,
				outputSink.out,
				fingerprints,
			); err != nil {
				slog.WarnContext(
					ctx,
					"cli.daemon.deploy.failed",
					"concern",
					"cli.daemon",
					"component",
					"clispec",
					"err",
					err,
				)

				return fmt.Errorf("daemon deploy: %w", err)
			}

			return nil
		},
		runResult: nil,
	}
}

type daemonProcessSpec struct {
	canonical string
	override  string
	short     string
	long      string
	example   string
	logEvent  string
	run       func(context.Context, *slog.Logger, ...daemonsvc.ExtraLoop) error
}

func daemonProcessOp[In Input, Out Prepared](spec daemonProcessSpec) Operation[In, Out] {
	return Operation[In, Out]{
		Name:       Name{Canonical: spec.canonical, CLIOverride: spec.override},
		Group:      daemonGroup,
		Surfaces:   SurfaceSet{CLI: true, MCP: false},
		outputKind: 0,
		Short:      spec.short,
		Long:       spec.long,
		Examples:   []string{spec.example},
		Args:       nil,
		Params:     nil,
		New: func() In {
			var zero In

			return zero
		},
		Children:       nil,
		MCPTaskSupport: "",
		MCPTaskRun:     nil,
		mcpTaskResult:  nil,
		Prepare: func(_ In) (Out, error) {
			var zero Out

			return zero, nil
		},
		Run: func(ctx context.Context, _ Out, _ Surface, _ ResultSink) error {
			slog.Info(spec.logEvent, "concern", "cli.daemon", "component", "clispec")
			log := slog.Default().With("component", "daemon")

			return spec.run(ctx, log)
		},
		runResult: nil,
	}
}

func daemonRunOp() Operation[daemonRunInput, daemonRunPayload] {
	return daemonProcessOp[daemonRunInput, daemonRunPayload](daemonProcessSpec{
		canonical: "daemon_run",
		override:  "run",
		short:     "Start the background daemon",
		long: "Start the background daemon process. launchd manages the daemon lifecycle and " +
			"invokes this entry point directly.",
		example:  "clyde daemon run",
		logEvent: "cli.daemon.invoked",
		run:      daemonsvc.RunCommandContext,
	})
}

func daemonWorkerOp() Operation[daemonWorkerInput, daemonWorkerPayload] {
	return daemonProcessOp[daemonWorkerInput, daemonWorkerPayload](daemonProcessSpec{
		canonical: "daemon_worker",
		override:  "worker",
		short:     "Run the daemon worker service",
		long: "Run the daemon worker service, the process that owns the public listeners. " +
			"The supervisor spawns the worker during startup and reload; it is not normally run directly.",
		example:  "clyde daemon worker",
		logEvent: "cli.daemon.worker.invoked",
		run:      daemonsvc.RunContext,
	})
}
