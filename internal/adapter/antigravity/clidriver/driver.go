package clidriver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/adapter/compat"
	"goodkind.io/clyde/internal/adapter/errcontract"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/livetrack"
)

const parallelToolCoalesceWindow = 25 * time.Millisecond

var errDriverPanic = errors.New("antigravity cli driver panic")

// DriverDeps configures an Antigravity agy acp CLI driver.
type DriverDeps struct {
	Config      config.AdapterAntigravity
	Supervisor  *clitransport.Supervisor
	Group       *livetrack.Group
	Logger      *slog.Logger
	SpawnClient func(ctx context.Context) (*ACPClient, error)
}

type activePromptTurn struct {
	mu        sync.Mutex
	writer    provider.EventWriter
	writeErr  error
	reasoning strings.Builder
	answer    strings.Builder
	usage     *acpTurnUsage
	resultCh  chan promptOutcome
}

type promptOutcome struct {
	result acpSessionPromptResult
	err    error
}

type activeSession struct {
	worker    *agyWorker
	sessionID string
	interrupt bool
	bridge    *clitransport.ToolBridge
}

// Driver executes Antigravity requests through a supervised agy acp worker.
type Driver struct {
	cfg         config.AdapterAntigravity
	supervisor  *clitransport.Supervisor
	log         *slog.Logger
	spawnClient func(ctx context.Context) (*ACPClient, error)

	conversations clitransport.Conversations[*activeSession]
	workers       *clitransport.Pool[*agyWorker]
}

var (
	_ clitransport.Driver = (*Driver)(nil)
	_ provider.Provider   = (*Driver)(nil)
)

// NewDriver creates an Antigravity CLI driver backed by agy acp --stdio.
//
// The worker process is started lazily on the first Execute call and tracked
// through deps.Group for daemon reload and shutdown cleanup.
//
// Results:
//   - driver: initialized Driver ready to execute Antigravity requests.
//   - error: nil unless required dependencies are missing.
func NewDriver(deps DriverDeps) (*Driver, error) {
	if err := validateStorage(deps.Config.CLI); err != nil {
		return nil, err
	}

	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}

	group := deps.Group
	if group == nil {
		group = livetrack.NewGroup(livetrack.GroupOptions{Log: log})
	}

	sup := deps.Supervisor
	if sup == nil {
		sup = clitransport.NewSupervisor(group, log)
	}

	return &Driver{
		cfg:           deps.Config,
		supervisor:    sup,
		log:           log,
		spawnClient:   deps.SpawnClient,
		conversations: clitransport.Conversations[*activeSession]{},
		workers: clitransport.NewPool[*agyWorker](
			deps.Config.CLI.ResolvedMaxWorkers(),
		).RecycleWhen(
			func(w *agyWorker) bool { return w.opened.Load() >= rotationLimit },
		),
	}, nil
}

// ID returns resolver.ProviderAntigravity.
//
// Results:
//   - id: resolver.ProviderAntigravity.
func (d *Driver) ID() resolver.ProviderID { return resolver.ProviderAntigravity }

// Capabilities reports the OpenAI fields that agy acp handles directly.
//
// Results:
//   - caps: Capabilities flags for compat field validation.
func (d *Driver) Capabilities() compat.CLICapabilities {
	var caps compat.CLICapabilities

	return caps
}

// Close terminates the supervised agy workers.
//
// The daemon invokes Close before it drains the worker group.
//
// Results:
//   - error: worker termination errors.
func (d *Driver) Close(ctx context.Context) error {
	d.conversations.Close(ctx)
	if err := d.workers.Close(); err != nil {
		d.log.WarnContext(ctx, "antigravity.cli.close_failed", "err", err)

		return fmt.Errorf("close agy workers: %w", err)
	}

	return nil
}

// Execute runs one OpenAI or Cursor turn through agy acp and emits normalized
// stream events onto writer.
//
// Only an exact continuation reuses a live session. A tool
// request ends the session and lets the caller execute the tool.
//
// Results:
//   - result: accumulated usage, tool call metadata, and finish reason.
//   - error: CLI startup, transport, or cancellation failure.
func (d *Driver) Execute(
	ctx context.Context,
	req resolver.ResolvedRequest,
	writer provider.EventWriter,
) (provider.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.CLI.ResolvedTurnTimeout())
	defer cancel()
	predict := func(ctx context.Context, prior *activeSession, output provider.EventWriter) (
		*activeSession,
		provider.Result,
		error,
	) {
		worker, release, err := d.workers.Acquire(ctx, "", req.ConversationKey(), d.spawn)
		if err != nil {
			return nil, provider.Result{}, cliUnavailableError("start agy acp worker", err)
		}
		defer release()
		session := prior
		if session == nil || session.worker != worker {
			session, err = d.newSession(ctx, worker, req)
			if err != nil {
				return nil, provider.Result{}, cliUnavailableError(
					"create isolated agy session (check agy login --status)",
					err,
				)
			}

			if err := configureSession(ctx, worker.ACPClient, session, req); err != nil {
				return session, provider.Result{}, cliUnavailableError(
					"configure agy acp session",
					err,
				)
			}
		} else {
			req.OpenAI.Messages = req.OpenAI.Messages[len(req.OpenAI.Messages)-1:]
		}

		session.interrupt = true
		turn := d.startPromptTurn(ctx, worker.ACPClient, session, buildPromptBlocks(req), output)
		result, err := d.awaitTurn(ctx, session, turn, output)

		return session, result, err
	}

	result, err := clitransport.Predict(ctx, &d.conversations, req, writer, predict)
	if err != nil {
		d.log.WarnContext(
			ctx,
			"antigravity.cli.prediction_failed",
			"error_type",
			fmt.Sprintf("%T", err),
		)

		return provider.Result{}, fmt.Errorf("request Antigravity prediction: %w", err)
	}

	return result, nil
}

func (d *Driver) newSession(
	ctx context.Context,
	worker *agyWorker,
	req resolver.ResolvedRequest,
) (*activeSession, error) {
	var bridge *clitransport.ToolBridge
	var servers []acpMCPServer
	if len(req.OpenAI.Tools) > 0 {
		var err error
		bridge, err = d.supervisor.NewToolBridge(ctx, req.OpenAI.Tools)
		if err != nil {
			d.log.Warn("antigravity.cli.tool_bridge_failed", "err", err)

			return nil, fmt.Errorf("start MCP tool bridge: %w", err)
		}

		servers = []acpMCPServer{
			{
				Type: acpMCPServerTypeHTTP,
				Name: acpMCPServerName,
				URL:  bridge.EndpointURL(),
				Headers: []acpHTTPHeader{
					{Name: "Authorization", Value: "Bearer " + bridge.AuthToken()},
				},
			},
		}
	}

	created, err := worker.NewSession(
		ctx,
		strings.TrimSpace(req.Cursor.WorkspacePath),
		servers,
		extractSystemPrompt(req),
	)
	if err != nil {
		if bridge != nil {
			_ = bridge.Close("antigravity.cli.session_new_failed")
		}

		return nil, err
	}

	worker.opened.Add(1)

	return &activeSession{
		worker:    worker,
		sessionID: created.SessionID,
		bridge:    bridge,
		interrupt: false,
	}, nil
}

func configureSession(
	ctx context.Context,
	client *ACPClient,
	session *activeSession,
	req resolver.ResolvedRequest,
) error {
	if req.Model != "" {
		if err := client.SetConfigOption(
			ctx,
			session.sessionID,
			acpConfigOptionModel,
			req.Model,
		); err != nil {
			return err
		}
	}

	effort := strings.TrimSpace(req.Effort.String())
	if effort != "" {
		if err := client.SetConfigOption(
			ctx,
			session.sessionID,
			acpConfigOptionEffort,
			effort,
		); err != nil {
			return err
		}
	}

	return nil
}

func (d *Driver) startPromptTurn(
	ctx context.Context,
	client *ACPClient,
	session *activeSession,
	blocks []acpContentBlock,
	writer provider.EventWriter,
) *activePromptTurn {
	turn := &activePromptTurn{
		mu:        sync.Mutex{},
		writer:    writer,
		writeErr:  nil,
		reasoning: strings.Builder{},
		answer:    strings.Builder{},
		usage:     nil,
		resultCh:  make(chan promptOutcome, 1),
	}

	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				d.log.ErrorContext(ctx, "antigravity.cli.prompt_panic", "err", errDriverPanic)
				var outcome promptOutcome
				outcome.err = errDriverPanic
				turn.resultCh <- outcome
			}
		}()
		res, err := client.Prompt(
			ctx,
			session.sessionID,
			blocks,
			func(update acpSessionUpdate) {
				turn.handleUpdate(ctx, update)
			},
		)
		turn.resultCh <- promptOutcome{result: res, err: err}
	}()

	return turn
}

func (t *activePromptTurn) detachWriter() {
	t.mu.Lock()
	t.writer = nil
	t.mu.Unlock()
}

func (t *activePromptTurn) handleUpdate(ctx context.Context, update acpSessionUpdate) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if update.Usage != nil {
		u := *update.Usage
		t.usage = &u
	}

	if update.Content == nil {
		return
	}

	if update.SessionUpdate == acpUpdateAgentMessage && update.Content.Data != "" &&
		t.writer != nil && t.writeErr == nil {
		t.writeErr = antigravity.WriteGenerated(
			ctx,
			t.writer,
			&t.answer,
			update.Content.MIMEType,
			update.Content.Data,
		)
	}

	if update.Content.Text == "" {
		return
	}

	switch update.SessionUpdate {
	case acpUpdateAgentThought:
		t.reasoning.WriteString(update.Content.Text)
		if t.writer != nil && t.writeErr == nil {
			var delta render.ReasoningDelta
			delta.Text = update.Content.Text
			t.writeErr = t.writer.WriteEvent(delta)
		}
	case acpUpdateAgentMessage:
		if t.writer != nil && t.writeErr == nil {
			t.answer.WriteString(update.Content.Text)
			t.writeErr = t.writer.WriteEvent(render.TextDelta{Text: update.Content.Text})
		}
	}
}

func (d *Driver) awaitTurn(
	ctx context.Context,
	session *activeSession,
	turn *activePromptTurn,
	writer provider.EventWriter,
) (provider.Result, error) {
	var result provider.Result
	defer turn.detachWriter()

	var bridgeCalls <-chan adapteropenai.ToolCall
	if session.bridge != nil {
		bridgeCalls = session.bridge.Calls()
	}

	select {
	case firstCall := <-bridgeCalls:
		return d.emitBridgedToolCalls(ctx, turn, writer, bridgeCalls, firstCall)
	case outcome := <-turn.resultCh:
		session.interrupt = ctx.Err() != nil

		return finishPromptOutcome(turn, outcome)
	case <-ctx.Done():
		d.log.WarnContext(ctx, "antigravity.cli.turn_cancelled", "err", ctx.Err())

		return result, fmt.Errorf("await agy turn: %w", ctx.Err())
	}
}

func (d *Driver) emitBridgedToolCalls(
	ctx context.Context,
	turn *activePromptTurn,
	writer provider.EventWriter,
	bridgeCalls <-chan adapteropenai.ToolCall,
	firstCall adapteropenai.ToolCall,
) (provider.Result, error) {
	var result provider.Result
	openAICalls, err := collectToolCalls(ctx, firstCall, bridgeCalls)
	if err != nil {
		return result, err
	}

	toolNames := make([]string, len(openAICalls))

	for index, call := range openAICalls {
		toolNames[index] = call.Function.Name
	}

	// Stop concurrent prompt updates before writing the final event for this request.
	turn.mu.Lock()
	turn.writer = nil
	writeErr := turn.writeErr
	reasoning := turn.reasoning.String()
	usage := turn.usage
	turn.mu.Unlock()
	if writeErr != nil {
		return result, writeErr
	}

	if writer != nil {
		if err := writer.WriteEvent(render.ToolCallDelta{
			ToolCalls:        openAICalls,
			NativePatchInput: nil,
		}); err != nil {
			d.log.Warn("antigravity.cli.write_tool_call_failed", "err", err)

			return result, fmt.Errorf("write bridged tool call: %w", err)
		}
	}

	result.Usage = usageFromACP(usage)
	result.FinishReason = "tool_calls"
	result.ToolCallCount = len(openAICalls)
	result.ToolCallNames = toolNames
	result.ReasoningSignaled = reasoning != ""
	result.ReasoningVisible = reasoning != ""
	result.ReasoningSummary = reasoning

	return result, nil
}

func finishPromptOutcome(
	turn *activePromptTurn,
	outcome promptOutcome,
) (provider.Result, error) {
	var result provider.Result
	if outcome.err != nil {
		return result, cliUnavailableError("execute agy acp prompt", outcome.err)
	}

	turn.mu.Lock()
	writeErr := turn.writeErr
	reasoning := turn.reasoning.String()
	usageRaw := turn.usage
	turn.mu.Unlock()

	if writeErr != nil {
		return result, writeErr
	}

	if outcome.result.Usage != nil {
		usageRaw = outcome.result.Usage
	} else if outcome.result.Meta != nil && outcome.result.Meta.Antigravity != nil &&
		outcome.result.Meta.Antigravity.TurnUsage != nil {
		usageRaw = outcome.result.Meta.Antigravity.TurnUsage
	}

	result.Usage = usageFromACP(usageRaw)
	result.FinishReason = finishReasonFromACP(outcome.result.StopReason, 0)
	result.ReasoningSignaled = reasoning != ""
	result.ReasoningVisible = reasoning != ""
	result.ReasoningSummary = reasoning

	return result, nil
}

func collectToolCalls(
	ctx context.Context,
	first adapteropenai.ToolCall,
	calls <-chan adapteropenai.ToolCall,
) ([]adapteropenai.ToolCall, error) {
	result := []adapteropenai.ToolCall{first}
	timer := time.NewTimer(parallelToolCoalesceWindow)
	defer timer.Stop()

	for {
		select {
		case next := <-calls:
			next.Index = len(result)
			result = append(result, next)
		case <-timer.C:
			return result, nil
		case <-ctx.Done():
			slog.WarnContext(ctx, "antigravity.cli.tool_coalesce_cancelled", "err", ctx.Err())

			return nil, fmt.Errorf("collect agy tool calls: %w", ctx.Err())
		}
	}
}

func cliUnavailableError(operation string, err error) error {
	return &antigravity.UpstreamError{
		Status:     http.StatusServiceUnavailable,
		Code:       "CLI_UNAVAILABLE",
		Message:    fmt.Sprintf("%s: %v", operation, err),
		Class:      errcontract.UpstreamClassServerError,
		Retryable:  false,
		RetryAfter: 0,
		Quota:      nil,
		Suspended:  false,
	}
}
