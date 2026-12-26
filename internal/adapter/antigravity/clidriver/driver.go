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
	"goodkind.io/clyde/internal/adapter/errcontract"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/livetrack"
)

const parallelToolCoalesceWindow = 25 * time.Millisecond

var (
	errDriverClosed = errors.New("antigravity cli driver closed")
	errDriverPanic  = errors.New("antigravity cli driver panic")
)

// DriverDeps configures an Antigravity agy acp CLI driver.
type DriverDeps struct {
	Config      config.AdapterAntigravity
	Supervisor  *clitransport.Supervisor
	Group       *livetrack.Group
	Logger      *slog.Logger
	SpawnClient func(ctx context.Context) (*ACPClient, error)
}

type activePromptTurn struct {
	mu          sync.Mutex
	cancel      context.CancelFunc
	writer      provider.EventWriter
	writeErr    error
	reasoning   strings.Builder
	answer      strings.Builder
	usage       *acpTurnUsage
	resultCh    chan promptOutcome
	toolCallsCh chan clitransport.BridgedToolCall
}

type promptOutcome struct {
	result acpSessionPromptResult
	err    error
}

type activeSession struct {
	inputs     sessionInputs
	sessionID  string
	bridge     *clitransport.ToolBridge
	model      string
	effort     string
	activeTurn *activePromptTurn
}

// Driver executes Antigravity requests through a supervised agy acp worker.
type Driver struct {
	cfg         config.AdapterAntigravity
	supervisor  *clitransport.Supervisor
	group       *livetrack.Group
	log         *slog.Logger
	spawnClient func(ctx context.Context) (*ACPClient, error)

	mu       sync.Mutex
	closed   bool
	proc     *clitransport.ManagedProcess
	client   *ACPClient
	sessions map[string]*activeSession
	turns    map[string]*conversationTurn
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
		cfg:         deps.Config,
		supervisor:  sup,
		group:       group,
		log:         log,
		spawnClient: deps.SpawnClient,
		mu:          sync.Mutex{},
		closed:      false,
		proc:        nil,
		client:      nil,
		sessions:    make(map[string]*activeSession),
		turns:       make(map[string]*conversationTurn),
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
func (d *Driver) Capabilities() clitransport.Capabilities {
	return clitransport.Capabilities{
		SupportsTemperature:     false,
		SupportsTopP:            false,
		SupportsMaxOutputTokens: false,
		SupportsStopSequences:   false,
		SupportsResponseFormat:  false,
		SupportsToolChoice:      false,
		SupportsImages:          true,
		SupportsAudio:           true,
	}
}

// Close cancels parked tool bridges and terminates the supervised agy worker.
//
// Results:
//   - error: worker termination error, if any.
func (d *Driver) Close(_ context.Context) error {
	d.mu.Lock()
	d.closed = true
	sessions := d.sessions
	d.sessions = make(map[string]*activeSession)
	client := d.client
	proc := d.proc
	d.client = nil
	d.proc = nil
	d.mu.Unlock()

	for _, sess := range sessions {
		if sess.bridge != nil {
			_ = sess.bridge.Close("antigravity.cli.driver_closed")
		}
	}

	if client != nil {
		_ = client.Close()
	}

	if proc != nil {
		if err := proc.Close("antigravity.cli.driver_closed"); err != nil {
			d.log.Warn("antigravity.cli.close_worker_failed", "err", err)

			return fmt.Errorf("close agy worker: %w", err)
		}
	}

	return nil
}

// Execute runs one OpenAI or Cursor turn through agy acp and emits normalized
// stream events onto writer.
//
// When trailing tool results match a parked ToolBridge on an active ACP
// session, Execute delivers those results and resumes streaming. Otherwise it
// opens or reuses an ACP session and runs a new prompt turn.
//
// Results:
//   - result: accumulated usage, tool call metadata, and finish reason.
//   - error: CLI startup, transport, or cancellation failure.
func (d *Driver) Execute(
	ctx context.Context,
	req resolver.ResolvedRequest,
	writer provider.EventWriter,
) (provider.Result, error) {
	var zero provider.Result

	convID := conversationKey(req)
	release, err := d.lockConversation(ctx, convID)
	if err != nil {
		return zero, cliUnavailableError("wait for the current agy turn", err)
	}
	defer release()

	client, err := d.ensureClient(ctx)
	if err != nil {
		return zero, cliUnavailableError("start agy acp worker", err)
	}

	inputs, err := resolveSessionInputs(req)
	if err != nil {
		return zero, cliUnavailableError("read agy session inputs", err)
	}

	trailingResults := extractTrailingToolResults(req.OpenAI.Messages)

	d.mu.Lock()
	existing := d.sessions[convID]
	d.mu.Unlock()

	if existing != nil && existing.inputs == inputs && existing.activeTurn != nil &&
		existing.bridge != nil &&
		len(trailingResults) > 0 {
		delivered, delErr := existing.bridge.DeliverToolResults(trailingResults)
		if delErr == nil && delivered > 0 {
			return d.awaitTurn(ctx, convID, existing, existing.activeTurn, writer)
		}
	}

	session, isNew, err := d.ensureSession(ctx, client, convID, req, inputs)
	if err != nil {
		return zero, cliUnavailableError("create agy acp session", err)
	}

	if err := d.syncSessionOptions(ctx, client, session, req); err != nil {
		if isNew {
			d.resetDeadClient(convID, session)
			_ = session.close(ctx, client)
		}

		return zero, cliUnavailableError("configure agy acp session", err)
	}

	blocks := buildPromptBlocks(req, isNew)
	turn := d.startPromptTurn(ctx, client, session, blocks, writer)
	session.activeTurn = turn

	return d.awaitTurn(ctx, convID, session, turn, writer)
}

func (d *Driver) ensureClient(ctx context.Context) (*ACPClient, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()

		return nil, errDriverClosed
	}

	if d.client != nil {
		select {
		case <-d.client.Done():
			d.client = nil
			d.proc = nil
			d.sessions = make(map[string]*activeSession)
		default:
			client := d.client
			d.mu.Unlock()

			return client, nil
		}
	}

	d.mu.Unlock()

	var client *ACPClient
	var proc *clitransport.ManagedProcess
	var err error

	if d.spawnClient != nil {
		client, err = d.spawnClient(ctx)
		if err != nil {
			d.log.Warn("antigravity.cli.spawn_failed", "err", err)

			return nil, fmt.Errorf("spawn agy worker: %w", err)
		}
	} else {
		args := []string{"acp", "--stdio"}
		if dir := strings.TrimSpace(d.cfg.CLI.AppDataDir); dir != "" {
			args = append(args, "--app-data-dir", dir)
		}

		args = append(args, d.cfg.CLI.Args...)
		proc, err = d.supervisor.Spawn(
			ctx,
			clitransport.ProcessSpec{
				Provider: resolver.ProviderAntigravity.String(),
				Binary:   d.cfg.CLI.ResolvedBinary(acpDefaultBinary),
				Args:     args,
				Env:      nil,
				Dir:      "",
			},
		)
		if err != nil {
			d.log.Warn("antigravity.cli.spawn_failed", "err", err)

			return nil, fmt.Errorf("spawn agy worker: %w", err)
		}

		client = NewACPClient(proc.Stdin(), proc.Stdout())
	}

	if err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		if proc != nil {
			_ = proc.Close("antigravity.cli.init_failed")
		}

		d.log.Warn("antigravity.cli.init_failed", "err", err)

		return nil, fmt.Errorf("initialize agy acp: %w", err)
	}

	if err := client.Authenticate(ctx); err != nil {
		_ = client.Close()
		if proc != nil {
			_ = proc.Close("antigravity.cli.auth_failed")
		}

		d.log.Warn("antigravity.cli.auth_failed", "err", err)

		return nil, fmt.Errorf("authenticate agy acp: %w", err)
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = client.Close()
		if proc != nil {
			_ = proc.Close("antigravity.cli.closed")
		}

		return nil, errDriverClosed
	}

	d.client = client
	d.proc = proc
	d.mu.Unlock()

	return client, nil
}

func (d *Driver) ensureSession(
	ctx context.Context,
	client *ACPClient,
	convID string,
	req resolver.ResolvedRequest,
	inputs sessionInputs,
) (*activeSession, bool, error) {
	d.mu.Lock()
	existing := d.sessions[convID]
	d.mu.Unlock()

	if existing != nil && existing.inputs == inputs && existing.activeTurn == nil {
		return existing, false, nil
	}

	if existing != nil {
		d.resetDeadClient(convID, existing)
		err := existing.close(ctx, client)
		if err != nil {
			return nil, false, err
		}
	}

	var bridge *clitransport.ToolBridge
	var servers []acpMCPServer
	if len(req.OpenAI.Tools) > 0 {
		var err error
		bridge, err = clitransport.NewToolBridge(
			ctx,
			d.group,
			req.OpenAI.Tools,
			d.cfg.CLI.ResolvedToolWaitTimeout(),
			d.log,
		)
		if err != nil {
			d.log.Warn("antigravity.cli.tool_bridge_failed", "err", err)

			return nil, false, fmt.Errorf("start MCP tool bridge: %w", err)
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

	created, err := client.NewSession(ctx, inputs.workspace, servers, inputs.instructions)
	if err != nil {
		if bridge != nil {
			_ = bridge.Close("antigravity.cli.session_new_failed")
		}

		return nil, false, err
	}

	session := &activeSession{
		inputs:     inputs,
		sessionID:  created.SessionID,
		bridge:     bridge,
		model:      "",
		effort:     "",
		activeTurn: nil,
	}

	d.mu.Lock()
	d.sessions[convID] = session
	d.mu.Unlock()

	return session, true, nil
}

func (d *Driver) syncSessionOptions(
	ctx context.Context,
	client *ACPClient,
	session *activeSession,
	req resolver.ResolvedRequest,
) error {
	if req.Model != "" && session.model != req.Model {
		if err := client.SetConfigOption(
			ctx,
			session.sessionID,
			acpConfigOptionModel,
			req.Model,
		); err != nil {
			return err
		}

		session.model = req.Model
	}

	effort := strings.TrimSpace(req.Effort.String())
	if effort != "" && session.effort != effort {
		if err := client.SetConfigOption(
			ctx,
			session.sessionID,
			acpConfigOptionEffort,
			effort,
		); err != nil {
			return err
		}

		session.effort = effort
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
		mu:          sync.Mutex{},
		cancel:      nil,
		writer:      writer,
		writeErr:    nil,
		reasoning:   strings.Builder{},
		answer:      strings.Builder{},
		usage:       nil,
		resultCh:    make(chan promptOutcome, 1),
		toolCallsCh: nil,
	}

	turnCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		d.cfg.CLI.ResolvedTurnTimeout(),
	)
	turn.cancel = cancel
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				d.log.Error(
					"antigravity.cli.prompt_panic",
					"err",
					fmt.Errorf("%w: %v", errDriverPanic, recovered),
				)
			}
		}()
		defer cancel()
		res, err := client.Prompt(
			turnCtx,
			session.sessionID,
			blocks,
			func(update acpSessionUpdate) {
				turn.handleUpdate(turnCtx, update)
			},
		)
		turn.resultCh <- promptOutcome{result: res, err: err}
	}()

	return turn
}

func (t *activePromptTurn) setWriter(writer provider.EventWriter) {
	t.mu.Lock()
	t.writer = writer
	t.writeErr = nil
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
	convID string,
	session *activeSession,
	turn *activePromptTurn,
	writer provider.EventWriter,
) (provider.Result, error) {
	var result provider.Result
	turn.setWriter(writer)

	var bridgeCalls <-chan clitransport.BridgedToolCall
	if session.bridge != nil {
		bridgeCalls = session.bridge.Calls()
	}

	select {
	case firstCall := <-bridgeCalls:
		return d.emitBridgedToolCalls(ctx, session, turn, writer, bridgeCalls, firstCall)
	case outcome := <-turn.resultCh:
		return d.finishPromptOutcome(convID, session, turn, outcome)
	case <-ctx.Done():
		if session.bridge != nil {
			session.bridge.CancelPending(ctx.Err())
		}

		d.log.Warn("antigravity.cli.turn_cancelled", "err", ctx.Err())

		return result, fmt.Errorf("await agy turn: %w", ctx.Err())
	}
}

func (d *Driver) emitBridgedToolCalls(
	ctx context.Context,
	session *activeSession,
	turn *activePromptTurn,
	writer provider.EventWriter,
	bridgeCalls <-chan clitransport.BridgedToolCall,
	firstCall clitransport.BridgedToolCall,
) (provider.Result, error) {
	var result provider.Result
	calls := []clitransport.BridgedToolCall{firstCall}
	coalesce := time.NewTimer(parallelToolCoalesceWindow)
	defer coalesce.Stop()

collectLoop:
	for {
		select {
		case nextCall := <-bridgeCalls:
			calls = append(calls, nextCall)
		case <-coalesce.C:
			break collectLoop
		case <-ctx.Done():
			session.bridge.CancelPending(ctx.Err())
			d.log.Warn("antigravity.cli.tool_coalesce_cancelled", "err", ctx.Err())

			return result, fmt.Errorf("collect bridged tool calls: %w", ctx.Err())
		}
	}

	openAICalls := make([]adapteropenai.ToolCall, 0, len(calls))

	toolNames := make([]string, 0, len(calls))
	for idx, call := range calls {
		openAICalls = append(
			openAICalls,
			adapteropenai.ToolCall{
				Index: idx,
				ID:    call.ID,
				Type:  "function",
				Function: adapteropenai.ToolCallFunction{
					Name:      call.Name,
					Arguments: string(call.Arguments),
				},
			},
		)
		toolNames = append(toolNames, call.Name)
	}

	if writer != nil {
		if err := writer.WriteEvent(render.ToolCallDelta{
			ToolCalls:        openAICalls,
			NativePatchInput: nil,
		}); err != nil {
			session.bridge.CancelPending(err)
			d.log.Warn("antigravity.cli.write_tool_call_failed", "err", err)

			return result, fmt.Errorf("write bridged tool call: %w", err)
		}
	}

	turn.mu.Lock()
	reasoning := turn.reasoning.String()
	turn.mu.Unlock()

	result.FinishReason = "tool_calls"
	result.ToolCallCount = len(openAICalls)
	result.ToolCallNames = toolNames
	result.ReasoningSignaled = reasoning != ""
	result.ReasoningVisible = reasoning != ""
	result.ReasoningSummary = reasoning

	return result, nil
}

func (d *Driver) finishPromptOutcome(
	convID string,
	session *activeSession,
	turn *activePromptTurn,
	outcome promptOutcome,
) (provider.Result, error) {
	var result provider.Result
	session.activeTurn = nil
	if outcome.err != nil {
		d.resetDeadClient(convID, session)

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

func (d *Driver) resetDeadClient(convID string, session *activeSession) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.client != nil {
		select {
		case <-d.client.Done():
			d.client = nil
			d.proc = nil
			d.sessions = make(map[string]*activeSession)

			return
		default:
		}
	}

	if d.sessions[convID] == session {
		delete(d.sessions, convID)
	}
}

func conversationKey(req resolver.ResolvedRequest) string {
	if id := strings.TrimSpace(req.Cursor.ConversationID); id != "" {
		return id
	}

	if key := strings.TrimSpace(clydeingress.ChatKey(req.Correlation)); key != "" {
		return key
	}

	return req.RequestID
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
