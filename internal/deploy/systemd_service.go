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

func (executor *executor) deployLinux(ctx context.Context) error {
	executor.logger.event(
		"deploy.linux.start",
		field{Key: fieldKeyUnit, Value: executor.config.SystemdUnit},
	)
	matches, err := executor.linuxServiceMatches()
	if err != nil {
		return err
	}

	if !matches {
		executor.logger.event(
			"branch.linux.changed_service_config",
			field{Key: fieldKeyUnit, Value: executor.config.SystemdUserUnit},
		)
		if executor.config.ReloadOnly {
			return executor.refuseDeployRequired(causeConfigMismatchOrMissing)
		}

		return executor.installLinuxService(
			ctx,
			reasonChangedServiceConfig,
			causeConfigMismatchOrMissing,
		)
	}

	executor.logger.event(
		"branch.linux.service_config_current",
		field{Key: fieldKeyUnit, Value: executor.config.SystemdUserUnit},
	)

	active, err := executor.linuxServiceActive(ctx)
	if err != nil {
		return err
	}

	if !active {
		executor.logger.event(
			"branch.linux.inactive_service",
			field{Key: fieldKeyUnit, Value: executor.config.SystemdUnit},
		)
		if executor.config.ReloadOnly {
			return executor.refuseDeployRequired(causeSystemdInactive)
		}

		return executor.installLinuxService(ctx, reasonInactiveService, causeSystemdInactive)
	}

	executor.logger.event(
		"branch.linux.service_active",
		field{Key: fieldKeyUnit, Value: executor.config.SystemdUnit},
	)

	return executor.reloadOrRestart(ctx)
}

func (executor *executor) installLinuxService(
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

	if err := executor.writeLinuxServiceUnit(ctx); err != nil {
		return err
	}

	if err := executor.runActionCommand(
		ctx,
		"action.install_service.linux.daemon_reload",
		command{name: systemctlCommand, args: []string{systemctlUserFlag, "daemon-reload"}},
	); err != nil {
		return err
	}

	if err := executor.runActionCommand(
		ctx,
		"action.install_service.linux.enable",
		command{
			name: systemctlCommand,
			args: []string{systemctlUserFlag, "enable", executor.config.SystemdUnit},
		},
	); err != nil {
		return err
	}

	if err := executor.runActionCommand(
		ctx,
		"action.install_service.linux.restart",
		command{
			name: systemctlCommand,
			args: []string{systemctlUserFlag, "restart", executor.config.SystemdUnit},
		},
	); err != nil {
		return err
	}

	statusOutput, err := executor.runActionCommandWithOutput(
		ctx,
		"action.install_service.linux.status",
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

	if err := executor.waitForReady(
		ctx,
		"action.install_service.linux.readiness",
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

func (executor *executor) writeLinuxServiceUnit(ctx context.Context) error {
	if err := executor.files.mkdirAll(
		filepath.Dir(executor.config.SystemdUserUnit),
		0o755,
	); err != nil {
		executor.logger.event(
			"action.install_service.failed",
			field{Key: fieldKeyStep, Value: "mkdir_systemd_dir"},
			field{Key: fieldKeyErr, Value: err.Error()},
		)
		slog.WarnContext(
			ctx,
			"deploy.install_linux.mkdir_systemd_dir_failed",
			"path",
			filepath.Dir(executor.config.SystemdUserUnit),
			"err",
			err,
		)

		return fmt.Errorf(
			"creating the systemd directory %s failed: %w",
			filepath.Dir(executor.config.SystemdUserUnit),
			err,
		)
	}

	label := strings.TrimSuffix(
		executor.config.SystemdUnit,
		filepath.Ext(executor.config.SystemdUnit),
	)
	rendered := executor.renderTemplate(linuxTemplate, label)
	if err := executor.files.writeFile(
		executor.config.SystemdUserUnit,
		rendered,
		0o644,
	); err != nil {
		executor.logger.event(
			"action.install_service.failed",
			field{Key: fieldKeyStep, Value: "write_systemd_unit"},
			field{Key: fieldKeyErr, Value: err.Error()},
		)
		slog.WarnContext(
			ctx,
			"deploy.install_linux.write_unit_failed",
			"path",
			executor.config.SystemdUserUnit,
			"err",
			err,
		)

		return fmt.Errorf(
			"writing the systemd unit file %s failed: %w",
			executor.config.SystemdUserUnit,
			err,
		)
	}

	return nil
}

func (executor *executor) restartLinuxService(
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
		"action.restart_service.linux.restart",
		command{
			name: systemctlCommand,
			args: []string{systemctlUserFlag, "restart", executor.config.SystemdUnit},
		},
	); err != nil {
		return err
	}

	statusOutput, err := executor.runActionCommandWithOutput(
		ctx,
		"action.restart_service.linux.status",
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

	if err := executor.waitForReady(
		ctx,
		"action.restart_service.linux.readiness",
		executor.expectedFingerprint(),
		statusOutput,
	); err != nil {
		return err
	}

	executor.logger.event(
		"action.restart_service.done",
		field{Key: fieldKeyReason, Value: string(currentReason)},
		field{Key: fieldKeyCause, Value: string(currentCause)},
	)

	return nil
}

func (executor *executor) linuxServiceMatches() (bool, error) {
	label := strings.TrimSuffix(
		executor.config.SystemdUnit,
		filepath.Ext(executor.config.SystemdUnit),
	)
	executor.logger.event(
		"linux.service_config.check",
		field{Key: fieldKeyUnit, Value: executor.config.SystemdUserUnit},
		field{Key: fieldKeyLabel, Value: label},
	)
	exists, err := executor.files.pathExists(executor.config.SystemdUserUnit)
	if err != nil {
		executor.logger.event(
			"linux.service_config.failed",
			field{Key: fieldKeyErr, Value: err.Error()},
		)
		slog.Warn(
			"deploy.linux.service_config_check_failed",
			"path",
			executor.config.SystemdUserUnit,
			"err",
			err,
		)

		return false, fmt.Errorf(
			"checking for the systemd unit file %s failed: %w",
			executor.config.SystemdUserUnit,
			err,
		)
	}

	if !exists {
		executor.logger.event(
			"linux.service_config.missing",
			field{Key: fieldKeyUnit, Value: executor.config.SystemdUserUnit},
		)

		return false, nil
	}

	rendered := executor.renderTemplate(linuxTemplate, label)
	current, err := executor.files.readFile(executor.config.SystemdUserUnit)
	if err != nil {
		executor.logger.event(
			"linux.service_config.failed",
			field{Key: fieldKeyErr, Value: err.Error()},
		)
		slog.Warn(
			"deploy.linux.service_config_read_failed",
			"path",
			executor.config.SystemdUserUnit,
			"err",
			err,
		)

		return false, fmt.Errorf(
			"reading the systemd unit file %s failed: %w",
			executor.config.SystemdUserUnit,
			err,
		)
	}

	if bytes.Equal(rendered, current) {
		executor.logger.event(
			"linux.service_config.match",
			field{Key: fieldKeyUnit, Value: executor.config.SystemdUserUnit},
		)

		return true, nil
	}

	executor.logger.event(
		"linux.service_config.mismatch",
		field{Key: fieldKeyUnit, Value: executor.config.SystemdUserUnit},
	)

	return false, nil
}

func (executor *executor) linuxServiceActive(ctx context.Context) (bool, error) {
	executor.logger.event(
		"linux.service_active.check",
		field{Key: fieldKeyUnit, Value: executor.config.SystemdUnit},
	)
	err := executor.runQuietCommand(
		ctx,
		"linux.service_active.command",
		command{
			name: systemctlCommand,
			args: []string{systemctlUserFlag, "is-active", "--quiet", executor.config.SystemdUnit},
		},
	)
	if err != nil {
		if runErr, ok := errors.AsType[*commandRunError](err); ok {
			executor.logger.event(
				"linux.service_active.false",
				field{Key: fieldKeyUnit, Value: executor.config.SystemdUnit},
				field{Key: fieldKeyStatus, Value: strconv.Itoa(runErr.result.normalizedExitCode())},
			)

			return false, nil
		}

		return false, err
	}

	executor.logger.event(
		"linux.service_active.true",
		field{Key: fieldKeyUnit, Value: executor.config.SystemdUnit},
	)

	return true, nil
}
