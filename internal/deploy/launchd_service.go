package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
)

type darwinRegistrationState string

const (
	darwinRegistrationMissing   darwinRegistrationState = "missing"
	darwinRegistrationLoaded    darwinRegistrationState = "loaded"
	darwinRegistrationUnhealthy darwinRegistrationState = "unhealthy"

	launchdSpawnFailedMarker = "job state = spawn failed"
	launchdNeedsLWCRMarker   = "needs LWCR update"
)

var (
	errUnexpectedLaunchdState = errors.New("unexpected launchd registration state")
	errLaunchdSpawnFailed     = errors.New("launchd service failed to spawn")
)

func (executor *executor) deployDarwin(ctx context.Context) error {
	executor.logger.event(
		"deploy.darwin.start",
		field{Key: fieldKeyLabel, Value: executor.config.LaunchdLabel},
	)
	matches, err := executor.darwinServiceMatches()
	if err != nil {
		return err
	}

	if !matches {
		executor.logger.event(
			"branch.darwin.changed_service_config",
			field{Key: fieldKeyPlist, Value: executor.config.LaunchdPlist},
		)
		if executor.config.ReloadOnly {
			return executor.refuseDeployRequired(causeConfigMismatchOrMissing)
		}

		return executor.installDarwinService(
			ctx,
			reasonChangedServiceConfig,
			causeConfigMismatchOrMissing,
		)
	}

	executor.logger.event(
		"branch.darwin.service_config_current",
		field{Key: fieldKeyPlist, Value: executor.config.LaunchdPlist},
	)

	registration, err := executor.darwinServiceState(ctx)
	if err != nil {
		return err
	}

	switch registration {
	case darwinRegistrationMissing:
		executor.logger.event(
			"branch.darwin.missing_service",
			field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
		)
		if executor.config.ReloadOnly {
			return executor.refuseDeployRequired(causeLaunchdNotLoaded)
		}

		return executor.installDarwinService(ctx, reasonMissingService, causeLaunchdNotLoaded)
	case darwinRegistrationUnhealthy:
		executor.logger.event(
			"branch.darwin.unhealthy_service",
			field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
			field{Key: fieldKeyCause, Value: string(causeLaunchdSpawnFailed)},
		)
		if executor.config.ReloadOnly {
			return executor.refuseDeployRequired(causeLaunchdSpawnFailed)
		}

		return executor.installDarwinService(ctx, reasonUnhealthyService, causeLaunchdSpawnFailed)
	case darwinRegistrationLoaded:
		executor.logger.event(
			"branch.darwin.service_loaded",
			field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
		)

		return executor.reloadOrRestart(ctx)
	default:
		slog.WarnContext(
			ctx,
			"deploy.darwin.unexpected_registration_state",
			"state",
			registration,
			"err",
			errUnexpectedLaunchdState,
		)

		return fmt.Errorf("%w %q", errUnexpectedLaunchdState, registration)
	}
}

func (executor *executor) installDarwinService(
	ctx context.Context,
	currentReason reason,
	currentCause cause,
) error {
	executor.outcome = outcome{
		action: actionInstallService,
		reason: currentReason,
		cause:  currentCause,
	}
	executor.logger.event(
		"action.install_service.selected",
		field{Key: fieldKeyReason, Value: string(currentReason)},
		field{Key: fieldKeyCause, Value: string(currentCause)},
	)

	if err := executor.writeDarwinServiceFiles(ctx); err != nil {
		return err
	}

	if err := executor.runActionCommand(
		ctx,
		"action.install_service.darwin.enable",
		command{name: launchctlCommand, args: []string{"enable", executor.darwinTarget()}},
	); err != nil {
		return err
	}

	_ = executor.runActionCommand(
		ctx,
		"action.install_service.darwin.bootout",
		command{
			name: launchctlCommand,
			args: []string{
				launchctlBootoutArgument,
				executor.darwinTarget(),
			},
		},
	)
	if err := executor.runActionCommand(
		ctx,
		"action.install_service.darwin.bootstrap",
		command{
			name: launchctlCommand,
			args: []string{
				"bootstrap",
				executor.config.LaunchdDomain,
				executor.config.LaunchdPlist,
			},
		},
	); err != nil {
		return err
	}

	statusOutput, err := executor.runActionCommandWithOutput(
		ctx,
		"action.install_service.darwin.status",
		command{
			name: launchctlCommand,
			args: []string{launchctlPrintArgument, executor.darwinTarget()},
		},
	)
	if err != nil {
		return err
	}

	if darwinServiceUnhealthy(statusOutput) {
		slog.WarnContext(
			ctx,
			"deploy.install_darwin.spawn_failed",
			"target",
			executor.darwinTarget(),
			"err",
			errLaunchdSpawnFailed,
		)

		return fmt.Errorf(
			"%w after bootstrap for %s: %s",
			errLaunchdSpawnFailed,
			executor.darwinTarget(),
			trimServiceStatus(statusOutput),
		)
	}

	if err := executor.waitForReady(
		ctx,
		"action.install_service.darwin.readiness",
		executor.expectedFingerprint(),
		statusOutput,
	); err != nil {
		return err
	}

	executor.logger.event(
		"action.install_service.done",
		field{Key: fieldKeyReason, Value: string(currentReason)},
		field{Key: fieldKeyCause, Value: string(currentCause)},
	)

	return nil
}

func (executor *executor) writeDarwinServiceFiles(ctx context.Context) error {
	if err := executor.files.mkdirAll(
		filepath.Dir(executor.config.LaunchdPlist),
		0o755,
	); err != nil {
		executor.logger.event(
			"action.install_service.failed",
			field{Key: fieldKeyStep, Value: "mkdir_launchd_dir"},
			field{Key: fieldKeyErr, Value: err.Error()},
		)
		slog.WarnContext(
			ctx,
			"deploy.install_darwin.mkdir_launchd_dir_failed",
			"path",
			filepath.Dir(executor.config.LaunchdPlist),
			"err",
			err,
		)

		return fmt.Errorf(
			"creating the launchd directory %s failed: %w",
			filepath.Dir(executor.config.LaunchdPlist),
			err,
		)
	}

	if err := executor.files.mkdirAll(filepath.Dir(executor.config.LogPath), 0o755); err != nil {
		executor.logger.event(
			"action.install_service.failed",
			field{Key: fieldKeyStep, Value: "mkdir_log_dir"},
			field{Key: fieldKeyErr, Value: err.Error()},
		)
		slog.WarnContext(
			ctx,
			"deploy.install_darwin.mkdir_log_dir_failed",
			"path",
			filepath.Dir(executor.config.LogPath),
			"err",
			err,
		)

		return fmt.Errorf(
			"creating the log directory %s failed: %w",
			filepath.Dir(executor.config.LogPath),
			err,
		)
	}

	rendered := executor.renderTemplate(darwinTemplate, executor.config.LaunchdLabel)
	if err := executor.files.writeFile(executor.config.LaunchdPlist, rendered, 0o644); err != nil {
		executor.logger.event(
			"action.install_service.failed",
			field{Key: fieldKeyStep, Value: "write_launchd_plist"},
			field{Key: fieldKeyErr, Value: err.Error()},
		)
		slog.WarnContext(
			ctx,
			"deploy.install_darwin.write_plist_failed",
			"path",
			executor.config.LaunchdPlist,
			"err",
			err,
		)

		return fmt.Errorf(
			"writing the launchd property list %s failed: %w",
			executor.config.LaunchdPlist,
			err,
		)
	}

	return nil
}

func (executor *executor) restartDarwinService(
	ctx context.Context,
	currentReason reason,
	currentCause cause,
) error {
	executor.outcome = outcome{
		action: actionRestartService,
		reason: currentReason,
		cause:  currentCause,
	}
	executor.logger.event(
		"action.restart_service.selected",
		field{Key: fieldKeyReason, Value: string(currentReason)},
		field{Key: fieldKeyCause, Value: string(currentCause)},
	)
	if err := executor.runActionCommand(
		ctx,
		"action.restart_service.darwin.kickstart",
		command{name: launchctlCommand, args: []string{"kickstart", "-k", executor.darwinTarget()}},
	); err != nil {
		return err
	}

	statusOutput, err := executor.runActionCommandWithOutput(
		ctx,
		"action.restart_service.darwin.status",
		command{
			name: launchctlCommand,
			args: []string{launchctlPrintArgument, executor.darwinTarget()},
		},
	)
	if err != nil {
		return err
	}

	if darwinServiceUnhealthy(statusOutput) {
		return executor.recoverDarwinRestart(
			ctx,
			"action.restart_service.darwin.recover_unhealthy",
			fmt.Errorf(
				"%w after kickstart for %s: %s",
				errLaunchdSpawnFailed,
				executor.darwinTarget(),
				trimServiceStatus(statusOutput),
			),
		)
	}

	if err := executor.waitForReady(
		ctx,
		"action.restart_service.darwin.readiness",
		executor.expectedFingerprint(),
		statusOutput,
	); err != nil {
		return executor.recoverDarwinRestart(
			ctx,
			"action.restart_service.darwin.recover_not_ready",
			err,
		)
	}

	executor.logger.event(
		"action.restart_service.done",
		field{Key: fieldKeyReason, Value: string(currentReason)},
		field{Key: fieldKeyCause, Value: string(currentCause)},
	)

	return nil
}

func (executor *executor) recoverDarwinRestart(
	ctx context.Context,
	eventName string,
	restartErr error,
) error {
	if executor.config.ReloadOnly {
		return restartErr
	}

	executor.logger.event(
		eventName,
		field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
		field{Key: fieldKeyErr, Value: restartErr.Error()},
	)
	slog.WarnContext(
		ctx,
		"deploy.darwin.restart_recovering_via_rebootstrap",
		"target",
		executor.darwinTarget(),
		"err",
		restartErr,
	)

	return executor.installDarwinService(ctx, reasonUnhealthyService, causeLaunchdSpawnFailed)
}

func (executor *executor) darwinServiceMatches() (bool, error) {
	executor.logger.event(
		"darwin.service_config.check",
		field{Key: fieldKeyPlist, Value: executor.config.LaunchdPlist},
	)
	exists, err := executor.files.pathExists(executor.config.LaunchdPlist)
	if err != nil {
		executor.logger.event(
			"darwin.service_config.failed",
			field{Key: fieldKeyErr, Value: err.Error()},
		)
		slog.Warn(
			"deploy.darwin.service_config_check_failed",
			"path",
			executor.config.LaunchdPlist,
			"err",
			err,
		)

		return false, fmt.Errorf(
			"checking for the launchd property list %s failed: %w",
			executor.config.LaunchdPlist,
			err,
		)
	}

	if !exists {
		executor.logger.event(
			"darwin.service_config.missing",
			field{Key: fieldKeyPlist, Value: executor.config.LaunchdPlist},
		)

		return false, nil
	}

	rendered := executor.renderTemplate(darwinTemplate, executor.config.LaunchdLabel)
	current, err := executor.files.readFile(executor.config.LaunchdPlist)
	if err != nil {
		executor.logger.event(
			"darwin.service_config.failed",
			field{Key: fieldKeyErr, Value: err.Error()},
		)
		slog.Warn(
			"deploy.darwin.service_config_read_failed",
			"path",
			executor.config.LaunchdPlist,
			"err",
			err,
		)

		return false, fmt.Errorf(
			"reading the launchd property list %s failed: %w",
			executor.config.LaunchdPlist,
			err,
		)
	}

	if bytes.Equal(rendered, current) {
		executor.logger.event(
			"darwin.service_config.match",
			field{Key: fieldKeyPlist, Value: executor.config.LaunchdPlist},
		)

		return true, nil
	}

	executor.logger.event(
		"darwin.service_config.mismatch",
		field{Key: fieldKeyPlist, Value: executor.config.LaunchdPlist},
	)

	return false, nil
}

func (executor *executor) darwinServiceState(ctx context.Context) (darwinRegistrationState, error) {
	executor.logger.event(
		"darwin.service_loaded.check",
		field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
	)
	output, err := executor.runQuietCommandWithOutput(
		ctx,
		"darwin.service_loaded.command",
		command{
			name: launchctlCommand,
			args: []string{launchctlPrintArgument, executor.darwinTarget()},
		},
	)
	if err != nil {
		if runErr, ok := errors.AsType[*commandRunError](err); ok {
			executor.logger.event(
				"darwin.service_loaded.false",
				field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
				field{Key: fieldKeyStatus, Value: strconv.Itoa(runErr.result.normalizedExitCode())},
			)

			return darwinRegistrationMissing, nil
		}

		return darwinRegistrationMissing, err
	}

	if darwinServiceUnhealthy(output) {
		executor.logger.event(
			"darwin.service_loaded.unhealthy",
			field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
			field{Key: fieldKeyCause, Value: string(causeLaunchdSpawnFailed)},
		)

		return darwinRegistrationUnhealthy, nil
	}

	executor.logger.event(
		"darwin.service_loaded.true",
		field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
	)

	return darwinRegistrationLoaded, nil
}

func darwinServiceUnhealthy(output string) bool {
	return strings.Contains(output, launchdSpawnFailedMarker) ||
		strings.Contains(output, launchdNeedsLWCRMarker)
}

func (executor *executor) darwinTarget() string {
	return executor.config.LaunchdDomain + "/" + executor.config.LaunchdLabel
}
