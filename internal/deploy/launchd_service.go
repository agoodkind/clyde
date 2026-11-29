package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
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

	loaded, err := executor.darwinServiceLoaded(ctx)
	if err != nil {
		return err
	}

	if !loaded {
		executor.logger.event(
			"branch.darwin.missing_service",
			field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
		)
		if executor.config.ReloadOnly {
			return executor.refuseDeployRequired(causeLaunchdNotLoaded)
		}

		return executor.installDarwinService(ctx, reasonMissingService, causeLaunchdNotLoaded)
	}

	executor.logger.event(
		"branch.darwin.service_loaded",
		field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
	)

	return executor.reloadOrRestart(ctx)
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
				executor.config.LaunchdDomain,
				executor.config.LaunchdPlist,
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

	if err := executor.runActionCommand(
		ctx,
		"action.install_service.darwin.status",
		command{
			name: launchctlCommand,
			args: []string{launchctlPrintArgument, executor.darwinTarget()},
		},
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

	if err := executor.runActionCommand(
		ctx,
		"action.restart_service.darwin.status",
		command{
			name: launchctlCommand,
			args: []string{launchctlPrintArgument, executor.darwinTarget()},
		},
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

func (executor *executor) darwinServiceLoaded(ctx context.Context) (bool, error) {
	executor.logger.event(
		"darwin.service_loaded.check",
		field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
	)
	err := executor.runQuietCommand(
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

			return false, nil
		}

		return false, err
	}

	executor.logger.event(
		"darwin.service_loaded.true",
		field{Key: fieldKeyTarget, Value: executor.darwinTarget()},
	)

	return true, nil
}

func (executor *executor) darwinTarget() string {
	return executor.config.LaunchdDomain + "/" + executor.config.LaunchdLabel
}
