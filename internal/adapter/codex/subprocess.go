package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"goodkind.io/clyde/codexwire"
	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/config"
)

const (
	cliPolicyChanged = "Session policy changed during startup; retry starting the thread"
	cliMaxMessage    = 64 << 20
)

var (
	errCLIHome = errors.New(
		"remove adapter.codex.cli.app_data_dir to use private worker storage",
	)
	errCLIStorageOverride = errors.New(
		"remove the storage override from adapter.codex.cli.args to keep Codex worker state private",
	)
)

// Codex accepts path overrides as flags and as dotted config keys.
func validateCLIStorage(cfg config.AdapterCLITransportConfig) error {
	if cfg.AppDataDir != "" {
		return errCLIHome
	}

	for index, arg := range cfg.Args {
		if arg == "--log-dir" || strings.HasPrefix(arg, "--log-dir=") {
			return errCLIStorageOverride
		}

		var assignment string
		switch {
		case arg == "-c" || arg == "--config":
			if index+1 < len(cfg.Args) {
				assignment = cfg.Args[index+1]
			}
		case strings.HasPrefix(arg, "--config="):
			assignment = strings.TrimPrefix(arg, "--config=")
		case strings.HasPrefix(arg, "-c"):
			assignment = strings.TrimPrefix(strings.TrimPrefix(arg, "-c"), "=")
		default:
			continue
		}

		if conflictsWithStorage(assignment) {
			return errCLIStorageOverride
		}
	}

	return nil
}

func conflictsWithStorage(assignment string) bool {
	key, value, _ := strings.Cut(assignment, "=")
	root, _, _ := strings.Cut(key, ".")
	name := strings.TrimSpace(root)
	if name == "cli_auth_credentials_store" || name == "mcp_oauth_credentials_store" {
		mode := strings.Trim(strings.TrimSpace(value), "'\"")

		return mode == "keyring" || mode == "auto"
	}

	paths := []string{
		"sqlite_home",
		"log_dir",
		"experimental_thread_store",
		"experimental_thread_store_endpoint",
	}

	return slices.Contains(paths, name)
}

// Only the app-server login and refresh methods receive these credentials.
type cliCredentials struct {
	accessToken string
	accountID   string
}

// The external login RPC requires type. A refresh reply omits it.
type cliAuthParams map[string]string

func (login cliCredentials) params() cliAuthParams {
	return cliAuthParams{"accessToken": login.accessToken, "chatgptAccountId": login.accountID}
}

func (p *Provider) cliLogin(ctx context.Context) (cliCredentials, error) {
	var login cliCredentials
	token, account, err := p.usageCredentials(ctx)
	if err != nil || token == "" || account == "" {
		return login, cliFailure(http.StatusUnauthorized, "Check the selected Codex login.")
	}

	login.accessToken = token
	login.accountID = account

	return login, nil
}

type cliProcess interface {
	Touch()
	Done() <-chan struct{}
	Close(reason string) error
}

type cliWorker struct {
	owner   *CLIDriver
	process cliProcess
	rpc     *clitransport.RPCClient
	account string
	storage *clitransport.Storage
}

func (d *CLIDriver) spawn(ctx context.Context, login cliCredentials) (*cliWorker, error) {
	cfg := d.backend.cfg.CLI
	var worker cliWorker
	worker.owner = d
	worker.account = login.accountID
	storage, err := clitransport.NewStorage()
	if err != nil {
		d.backend.log.WarnContext(ctx, "adapter.codex.cli.home_failed", "err", err)

		return nil, fmt.Errorf("create private Codex worker directory: %w", err)
	}

	worker.storage = storage
	home := storage.Path()
	spec := clitransport.ProcessSpec{
		Provider: d.ID().String(),
		Binary:   cfg.ResolvedBinary("codex"),
		Args:     append([]string{"app-server", "--stdio"}, cfg.Args...),
		Env:      []string{"CODEX_HOME=" + home, "CODEX_SQLITE_HOME=" + home},
		Dir:      home,
	}
	proc, err := d.supervisor.Spawn(ctx, spec)
	if err != nil {
		fail := cliFailure(
			http.StatusServiceUnavailable,
			"Cannot start codex app-server. Check adapter.codex.cli.binary.",
		)

		return nil, errors.Join(fail, worker.Close())
	}

	worker.process = proc
	worker.rpc = clitransport.NewRPCClient(
		proc.Stdin(),
		proc.Stdout(),
		"",
		cliMaxMessage,
		worker.receive,
		cliEventRoute,
	)
	if err := worker.initialize(ctx, login); err != nil {
		return nil, errors.Join(err, worker.Close())
	}

	return &worker, nil
}

func (w *cliWorker) Done() <-chan struct{} { return w.rpc.Done() }

func (w *cliWorker) Close() error {
	w.owner.backend.log.Debug("adapter.codex.cli.worker_closing")
	var err error
	if w.rpc != nil {
		err = w.rpc.Close()
	}

	if w.process != nil {
		err = errors.Join(err, w.process.Close("codex.cli.closed"))
	}

	if failure := w.storage.Close(); failure != nil {
		w.owner.backend.log.Warn("adapter.codex.cli.storage_close_failed", "err", failure)
		err = errors.Join(err, failure)
	}

	return err
}

func (w *cliWorker) initialize(ctx context.Context, login cliCredentials) error {
	var init initializeParams
	init.ClientInfo.Name = "clyde"
	init.ClientInfo.Version = "1"
	var caps RPCInitializeCapabilities
	caps.ExperimentalAPI = true
	init.Capabilities = &caps
	if err := cliCall(ctx, w.rpc, "initialize", init, nil); err != nil {
		return err
	}

	var ready clitransport.RPCEnvelope
	ready.Method = "initialized"
	if err := w.rpc.WriteEnvelope(ctx, ready); err != nil {
		w.owner.backend.log.WarnContext(ctx, "adapter.codex.cli.ready_failed", "err", err)

		return fmt.Errorf("notify Codex of initialization: %w", err)
	}

	params := login.params()
	params["type"] = "chatgptAuthTokens"
	var response cliLoginResult
	if err := cliCall(ctx, w.rpc, "account/login/start", params, &response); err != nil {
		return err
	}

	if response.Type != params["type"] {
		return cliFailure(
			http.StatusUnauthorized,
			"Codex did not confirm the selected ChatGPT login.",
		)
	}

	return nil
}

type cliHistory struct {
	ThreadID string                `json:"threadId"`
	Items    []codexwire.InputItem `json:"items"`
}

type cliInterrupt struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type cliLoginResult struct {
	Type string `json:"type"`
}

func (initializeParams) RPCParams() {}
func (cliAuthParams) RPCParams()    {}

func (threadStartParams) RPCParams() {}
func (cliHistory) RPCParams()        {}

func (turnStartParams) RPCParams() {}
func (cliInterrupt) RPCParams()    {}

func (threadUnsubscribeParams) RPCParams() {}

func (*threadStartResponse) RPCResult() {}
func (*cliLoginResult) RPCResult()      {}
func (*cliTurnResponse) RPCResult()     {}

func cliCall(
	ctx context.Context,
	client *clitransport.RPCClient,
	method string,
	params clitransport.RPCParams,
	result clitransport.RPCResult,
) error {
	err := client.CallTyped(ctx, method, params, result)
	// Codex cancels startup if policy changes before it creates the thread.
	// This retry never repeats a generation.
	if method == "thread/start" && policyChanged(err) {
		slog.WarnContext(ctx, "adapter.codex.cli.policy_changed", "retry", true)
		err = client.CallTyped(ctx, method, params, result)
	}

	if err == nil {
		return nil
	}

	if ctx.Err() != nil {
		slog.WarnContext(ctx, "adapter.codex.cli.cancelled", "method", method, "err", ctx.Err())

		return fmt.Errorf("cancel Codex %s: %w", method, ctx.Err())
	}

	if method == "account/login/start" {
		return cliFailure(http.StatusUnauthorized, "Codex rejected the selected ChatGPT login.")
	}

	if rpc, ok := errors.AsType[*clitransport.RPCError](err); ok {
		if rpc.Code == -32602 {
			return cliFailure(http.StatusBadRequest, "Codex rejected "+method+": "+rpc.Message)
		}

		return cliFailure(http.StatusBadGateway, "Codex "+method+" failed: "+rpc.Message)
	}

	return cliFailure(http.StatusServiceUnavailable, "Codex app-server stopped during "+method)
}

func policyChanged(err error) bool {
	rpc, ok := errors.AsType[*clitransport.RPCError](err)

	return ok && rpc.Message == cliPolicyChanged
}

func (w *cliWorker) newThread(ctx context.Context, input cliInput) (*cliThread, error) {
	var started threadStartResponse
	if err := cliCall(ctx, w.rpc, "thread/start", input.start, &started); err != nil {
		return nil, err
	}

	if started.Thread.ID == "" {
		return nil, errCLITurnLost
	}

	thread := &cliThread{worker: w, id: started.Thread.ID}
	if !started.IsolatedDynamicTools {
		return thread, cliFailure(
			http.StatusServiceUnavailable,
			"Install a Codex CLI that confirms isolatedDynamicTools.",
		)
	}

	if started.Model != "" && started.Model != input.start.Model {
		return thread, &UnsupportedModelError{
			Message: "Codex selected a different model from the requested model.",
		}
	}

	if len(input.history) > 0 {
		err := cliCall(
			ctx,
			w.rpc,
			"thread/inject_items",
			cliHistory{ThreadID: thread.id, Items: input.history},
			nil,
		)
		if err != nil {
			return thread, err
		}
	}

	return thread, nil
}

func cliEventRoute(msg clitransport.RPCEnvelope) string {
	if len(msg.ID) > 0 && msg.Method != "item/tool/call" {
		return ""
	}

	var route struct {
		ThreadID string `json:"threadId"`
	}
	if json.Unmarshal(msg.Params, &route) != nil {
		return ""
	}

	return route.ThreadID
}

func (w *cliWorker) receive(client *clitransport.RPCClient, msg clitransport.RPCEnvelope) {
	if len(msg.ID) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(
		context.Background(),
		w.owner.backend.cfg.CLI.ResolvedTurnTimeout(),
	)
	defer cancel()
	if msg.Method == "account/chatgptAuthTokens/refresh" {
		w.refresh(ctx, client, msg.ID)

		return
	}

	rejectCLIRequest(ctx, client, msg.ID)
}

func rejectCLIRequest(ctx context.Context, client *clitransport.RPCClient, id json.RawMessage) {
	var reply clitransport.RPCEnvelope
	reply.ID = id
	reply.Error = &clitransport.RPCError{
		Code:    -32601,
		Message: "Only caller-declared tools are available.",
	}
	_ = client.WriteEnvelope(ctx, reply)
}

func (w *cliWorker) refresh(
	ctx context.Context,
	client *clitransport.RPCClient,
	requestID json.RawMessage,
) {
	if source, ok := w.owner.backend.auth.(provider.AuthRefresher); ok {
		if _, err := source.ForceRefresh(ctx); err != nil {
			rejectCLIRequest(ctx, client, requestID)

			return
		}
	}

	login, err := w.owner.backend.cliLogin(ctx)
	if err != nil || login.accountID != w.account {
		rejectCLIRequest(ctx, client, requestID)

		return
	}

	var reply clitransport.RPCEnvelope
	reply.ID = requestID
	reply.Result, err = json.Marshal(login.params())
	if err != nil {
		rejectCLIRequest(ctx, client, requestID)

		return
	}

	_ = client.WriteEnvelope(ctx, reply)
}
