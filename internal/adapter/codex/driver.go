package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/adapter/compat"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/quota"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/livetrack"
)

// CLIDriver uses the selected Codex login and the installed app-server.
// Only an exact continuation can reuse an isolated worker thread.
type CLIDriver struct {
	backend       *Provider
	supervisor    *clitransport.Supervisor
	workers       *clitransport.Pool[*cliWorker]
	conversations clitransport.Conversations[*cliThread]
}

var _ clitransport.Driver = (*CLIDriver)(nil)

// NewCLIDriver configures the local Codex transport.
//
// Workers start after the caller selects a login.
//
// Results:
//   - driver: a reusable client for isolated predictions.
//   - error: missing authentication or process supervision.
func NewCLIDriver(
	deps provider.Deps,
	supervisor *clitransport.Supervisor,
	group *livetrack.Group,
) (*CLIDriver, error) {
	if deps.Auth == nil {
		return nil, provider.ErrAuthMissing
	}

	if supervisor == nil || group == nil {
		return nil, errCLISupervisor
	}

	if err := validateCLIStorage(deps.Config.Codex.CLI); err != nil {
		return nil, err
	}

	var driver CLIDriver
	driver.backend = newProviderBase(deps)
	driver.supervisor = supervisor
	driver.workers = clitransport.NewPool[*cliWorker](deps.Config.Codex.CLI.ResolvedMaxWorkers())

	return &driver, nil
}

// ID identifies the provider for model routing.
//
// Both Codex transports use the same catalog.
//
// Results:
//   - id: the Codex provider identifier.
func (d *CLIDriver) ID() resolver.ProviderID { return d.backend.ID() }

// Capabilities reports the controls available on isolated turns.
//
// The adapter checks these before the first response event.
//
// Results:
//   - caps: support for structured output.
func (*CLIDriver) Capabilities() compat.CLICapabilities {
	var caps compat.CLICapabilities
	caps.SupportsResponseFormat = true

	return caps
}

// AttachmentSupport reports the file types accepted by app-server.
//
// The adapter resolves supported attachments before starting a worker.
//
// Results:
//   - options: image and text input support.
func (*CLIDriver) AttachmentSupport() openai.AttachmentOptions {
	var options openai.AttachmentOptions
	options.AllowImages = true

	return options
}

// ReadUsage returns account limits.
//
// The selected login also authenticates predictions.
//
// Results:
//   - snapshot: the account's current quota windows.
//   - error: a login or quota request failure.
func (d *CLIDriver) ReadUsage(ctx context.Context) (quota.UsageSnapshot, error) {
	return d.backend.ReadUsage(ctx)
}

// RestoreResponseHistory applies the provider's reasoning replay policy.
//
// The caller must supply a saved response reference.
//
// Results:
//   - input: the original items with eligible reasoning restored.
//   - error: invalid saved history.
func (d *CLIDriver) RestoreResponseHistory(
	req *resolver.ResolvedRequest,
	in json.RawMessage,
	out json.RawMessage,
) (json.RawMessage, error) {
	return d.backend.RestoreResponseHistory(req, in, out)
}

// Execute requests one prediction from the supplied history.
//
// The caller decides whether to run each requested tool.
//
// Results:
//   - result: usage and finish reason for the first model response.
//   - error: the request, worker or output failure.
func (d *CLIDriver) Execute(
	ctx context.Context,
	req resolver.ResolvedRequest,
	writer provider.EventWriter,
) (provider.Result, error) {
	var zero provider.Result
	input, err := d.backend.prepareCLI(req)
	if err != nil {
		return zero, err
	}

	ctx, cancel := context.WithTimeout(ctx, d.backend.cfg.CLI.ResolvedTurnTimeout())
	defer cancel()
	predict := func(ctx context.Context, prior *cliThread, output provider.EventWriter) (
		*cliThread,
		provider.Result,
		error,
	) {
		login, err := d.backend.cliLogin(ctx)
		if err != nil {
			return nil, zero, err
		}

		worker, release, err := d.workers.Acquire(
			ctx,
			login.accountID,
			req.ConversationKey(),
			func(ctx context.Context) (*cliWorker, error) { return d.spawn(ctx, login) },
		)
		if err != nil {
			d.backend.log.WarnContext(ctx, "adapter.codex.cli.worker_failed", "err", err)

			return nil, zero, fmt.Errorf("acquire Codex worker: %w", err)
		}
		defer release()

		replay := input.requiresReplay()
		thread := prior
		if replay || thread == nil || thread.worker != worker {
			thread, err = worker.newThread(ctx, input)
			if err != nil {
				return thread, zero, err
			}
		}

		result, err := thread.predict(ctx, input, output)
		if replay {
			thread.Close(ctx)
			thread = nil
		}

		return thread, result, err
	}
	result, err := clitransport.Predict(ctx, &d.conversations, req, writer, predict)
	if err != nil {
		d.backend.log.WarnContext(
			ctx,
			"adapter.codex.cli.prediction_failed",
			"error_type",
			fmt.Sprintf("%T", err),
		)

		return zero, fmt.Errorf("request Codex prediction: %w", err)
	}

	return result, nil
}

// Close terminates the supervised app servers.
//
// The daemon stops the processes before draining the worker group.
//
// Results:
//   - error: any failure to close a worker or remove its temporary home.
func (d *CLIDriver) Close(ctx context.Context) error {
	d.backend.log.DebugContext(ctx, "adapter.codex.cli.closing")
	d.conversations.Close(ctx)
	if err := d.workers.Close(); err != nil {
		d.backend.log.WarnContext(ctx, "adapter.codex.cli.close_failed", "err", err)

		return fmt.Errorf("close Codex workers: %w", err)
	}

	return nil
}

var (
	errCLITurnLost   = errors.New("codex app-server stopped before the turn completed")
	errCLISupervisor = errors.New("codex CLI requires a supervised worker group")
)

func cliFailure(status int, message string) error {
	return &UpstreamStatusError{Status: status, Snippet: message, RetryAfter: ""}
}
