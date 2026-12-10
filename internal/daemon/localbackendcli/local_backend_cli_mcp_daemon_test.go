package localbackendcli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/v2/server"
	"github.com/spf13/cobra"
	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/cli/output"
	"goodkind.io/clyde/internal/clispec"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/sandbox"
	testcommand "goodkind.io/clyde/internal/testcli/command"
)

type localProofSearchRequest struct {
	Query           string  `json:"query"`
	Backend         string  `json:"backend,omitempty"`
	Provider        string  `json:"provider,omitempty"`
	Workspace       string  `json:"workspace,omitempty"`
	Roles           string  `json:"roles,omitempty"`
	After           string  `json:"after,omitempty"`
	Before          string  `json:"before,omitempty"`
	Limit           int     `json:"limit,omitempty"`
	Offset          int     `json:"offset,omitempty"`
	IncludeArchived bool    `json:"include_archived,omitempty"`
	ConversationID  string  `json:"conversation_id,omitempty"`
	MinScore        float64 `json:"min_score,omitempty"`
}

type localProofConversation struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	WorkspaceRoot string `json:"workspace_root"`
	Archived      bool   `json:"archived"`
}

type localProofMatch struct {
	Conversation localProofConversation `json:"conversation"`
	MessageIndex int                    `json:"message_index"`
	Role         string                 `json:"role"`
	Timestamp    time.Time              `json:"timestamp"`
	Score        float64                `json:"score"`
	Snippet      string                 `json:"snippet"`
}

type localProofSearchOutput struct {
	ReturnedCount int               `json:"returned_count"`
	Limit         int               `json:"limit"`
	Offset        int               `json:"offset"`
	HasMore       bool              `json:"has_more"`
	Source        string            `json:"source"`
	Matches       []localProofMatch `json:"matches"`
}

type localProofToolCall struct {
	Name      string                  `json:"name"`
	Arguments localProofSearchRequest `json:"arguments"`
}

type localProofRPCRequest struct {
	JSONRPC string             `json:"jsonrpc"`
	ID      int                `json:"id"`
	Method  string             `json:"method"`
	Params  localProofToolCall `json:"params"`
}

type localProofToolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type localProofToolResult struct {
	IsError           bool                    `json:"isError"`
	Content           []localProofToolContent `json:"content"`
	StructuredContent *localProofSearchOutput `json:"structuredContent"`
}

type localProofRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type localProofRPCResponse struct {
	ID     int                   `json:"id"`
	Result *localProofToolResult `json:"result"`
	Error  *localProofRPCError   `json:"error"`
}

type localProofUpsertRecord struct {
	Time                 time.Time `json:"time"`
	Message              string    `json:"msg"`
	Conversations        int       `json:"conversations"`
	RowsWritten          int       `json:"rows_written"`
	WrittenConversations []string  `json:"written_conversations"`
	VectorsEmbedded      int       `json:"vectors_embedded"`
}

type localProofMatchKey struct {
	conversationID string
	messageIndex   int
	role           string
}

type localProofSurface struct {
	name   string
	search func(request localProofSearchRequest) (localProofSearchOutput, error)
}

type localProofDaemon struct {
	binaryPath  string
	roots       sandbox.Roots
	environment []string
	stderr      *localProofBuffer
	stop        func()
}

type localProofBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *localProofBuffer) Write(content []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.Write(content)
}

func (b *localProofBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.String()
}

func localProofProviderEnvironment(t *testing.T, home string) []string {
	t.Helper()
	environment := []string{
		"HOME=" + home,
		"CODEX_HOME=" + filepath.Join(home, ".codex"),
		"CODEX_SQLITE_HOME=" + filepath.Join(home, ".codex"),
	}

	for _, name := range []string{
		"CLYDE_CURSOR_PROJECTS_DIRS",
		"CLYDE_CURSOR_DATA_DIRS",
		"CLYDE_ZED_DATA_DIRS",
		"CLYDE_GEMINI_HOME",
		"COPILOT_HOME",
	} {
		directory := filepath.Join(home, "providers", name)
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatalf("create %s: %v", directory, err)
		}

		environment = append(environment, name+"="+directory)
	}

	return environment
}

func startLocalProofDaemon(
	t *testing.T,
	binaryPath string,
	home string,
	flags ...string,
) *localProofDaemon {
	t.Helper()
	providerEnvironment := localProofProviderEnvironment(t, home)
	arguments := append([]string{"daemon", "sandbox"}, flags...)
	command := exec.Command(binaryPath, arguments...)
	command.Env = environmentWith(providerEnvironment...)
	stderr := &localProofBuffer{mu: sync.Mutex{}, buffer: bytes.Buffer{}}
	command.Stderr = stderr
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatalf("open sandbox daemon stdout: %v", err)
	}

	if err := command.Start(); err != nil {
		t.Fatalf("start sandbox daemon: %v", err)
	}

	exited := make(chan error, 1)
	rootLine := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if root, found := strings.CutPrefix(line, sandboxRootBannerPrefix); found {
				select {
				case rootLine <- strings.TrimSpace(root):
				default:
				}
			}
		}

		exited <- command.Wait()
	}()
	stop := sync.OnceFunc(func() {
		if err := command.Process.Signal(os.Interrupt); err != nil {
			t.Logf("interrupt sandbox daemon: %v", err)
		}

		select {
		case <-exited:
		case <-time.After(sandboxStopTimeout):
			_ = command.Process.Kill()
			t.Errorf("sandbox daemon did not stop after interrupt; stderr:\n%s", stderr.String())
		}
	})
	t.Cleanup(stop)

	select {
	case base := <-rootLine:
		roots := sandbox.Roots{
			Base:    base,
			State:   filepath.Join(base, "state"),
			Config:  filepath.Join(base, "config"),
			Cache:   filepath.Join(base, "cache"),
			Runtime: filepath.Join(base, "run"),
		}
		environment := providerEnvironment

		for _, variable := range sandbox.Env(roots) {
			environment = append(environment, variable.Name+"="+variable.Value)
		}

		fixture := &localProofDaemon{
			binaryPath:  binaryPath,
			roots:       roots,
			environment: environmentWith(environment...),
			stderr:      stderr,
			stop:        stop,
		}
		fixture.waitForControl(t)

		return fixture
	case exitErr := <-exited:
		exited <- exitErr
		t.Fatalf("sandbox daemon exited before printing its root: %v\n%s", exitErr, stderr.String())
	case <-time.After(sandboxStartTimeout):
		t.Fatalf("sandbox daemon did not print its root; stderr:\n%s", stderr.String())
	}

	return nil
}

func (d *localProofDaemon) surfaces() []localProofSurface {
	return []localProofSurface{
		{name: "clyde conversation search", search: d.searchCLI},
		{name: "clyde_search", search: d.searchMCP},
	}
}

func (d *localProofDaemon) controlContext(ctx context.Context) context.Context {
	return localProofControlContext(ctx, d.roots.Runtime)
}

func localProofControlContext(ctx context.Context, runtimeRoot string) context.Context {
	return daemon.WithControlSocket(ctx, filepath.Join(runtimeRoot, "clyde", "daemon.sock"))
}

func localProofControlFromEnvironment(
	ctx context.Context,
	environment []string,
) (context.Context, error) {
	for _, entry := range environment {
		if root, ok := strings.CutPrefix(entry, "XDG_RUNTIME_DIR="); ok && filepath.IsAbs(root) {
			return localProofControlContext(ctx, root), nil
		}
	}

	return nil, errors.New("sandbox requires an absolute XDG_RUNTIME_DIR")
}

var localProofMCPServer = func() *server.MCPServer {
	mcpServer := server.NewMCPServer("clyde", "test")
	clispec.RenderMCP(clispec.NewConversationRegistry(), mcpServer)

	return mcpServer
}()

func callLocalProofMCP(
	t *testing.T,
	environment []string,
	call []byte,
	response *exportProbeRPCResponse,
) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), localProofCommandTimeout)
	defer cancel()
	ctx, err := localProofControlFromEnvironment(ctx, environment)
	if err != nil {
		return err
	}

	restore := useProofProviderEnvironment(t, environment)
	defer restore()
	raw, err := json.Marshal(localProofMCPServer.HandleMessage(ctx, call))
	if err != nil {
		return fmt.Errorf("encode MCP response: %w", err)
	}

	if err := json.Unmarshal(raw, response); err != nil {
		return fmt.Errorf("decode MCP response: %w", err)
	}

	if response.ID != exportProbeRequestID {
		return fmt.Errorf("MCP returned response id %d, want %d", response.ID, exportProbeRequestID)
	}

	return nil
}

func (d *localProofDaemon) waitForControl(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(d.controlContext(t.Context()), sandboxStartTimeout)
	defer cancel()
	ticker := time.NewTicker(localProofPollDelay)
	defer ticker.Stop()

	for {
		if _, err := daemon.GetSearchFreshness(ctx); err == nil {
			return
		}

		select {
		case <-ctx.Done():
			t.Fatalf(
				"sandbox daemon did not answer readiness RPC: %v\n%s",
				ctx.Err(),
				d.stderr.String(),
			)
		case <-ticker.C:
		}
	}
}

func waitForProofConversation(t *testing.T, environment []string, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), localProofReadyTimeout)
	defer cancel()
	ctx, err := localProofControlFromEnvironment(ctx, environment)
	if err != nil {
		t.Fatal(err)
	}

	ticker := time.NewTicker(localProofPollDelay)
	defer ticker.Stop()

	for {
		if _, err := daemon.GetConversation(ctx, id, 1); err == nil {
			return
		}

		select {
		case <-ctx.Done():
			t.Fatalf("sandbox daemon did not load conversation %s: %v", id, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (d *localProofDaemon) searchRPC(
	ctx context.Context,
	options conversation.SearchConversationsOptions,
) (conversation.SearchConversationsResult, error) {
	return daemon.SearchConversations(d.controlContext(ctx), options)
}

func (d *localProofDaemon) runConversationCommand(
	ctx context.Context,
	arguments ...string,
) (string, string, error) {
	return runProofConversationCommand(d.controlContext(ctx), arguments...)
}

func runProofConversationCommand(
	ctx context.Context,
	arguments ...string,
) (string, string, error) {
	var stdout, stderr bytes.Buffer
	factory := &cli.Factory{
		IOStreams: &cli.IOStreams{Out: &stdout, Err: &stderr},
	}
	root := &cobra.Command{Use: "clyde", SilenceErrors: true, SilenceUsage: true}
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	output.PersistentFlag(root)
	root.AddCommand(clispec.RenderCobra(clispec.NewConversationRegistry(), factory)...)
	root.SetArgs(arguments)
	err := root.ExecuteContext(ctx)
	if err != nil {
		fmt.Fprintln(&stderr, "Error:", err)
	}

	return stdout.String(), stderr.String(), err
}

// useProofProviderEnvironment scopes local artifact reads to the fixture for a
// serial test. Keep the previous environment available for the next command.
func useProofProviderEnvironment(t *testing.T, environment []string) func() {
	t.Helper()
	previous := make(map[string]*string)

	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}

		switch key {
		case "HOME", "CODEX_HOME", "CODEX_SQLITE_HOME", "COPILOT_HOME",
			"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
			"CLYDE_CURSOR_PROJECTS_DIRS", "CLYDE_CURSOR_DATA_DIRS", "CLYDE_ZED_DATA_DIRS", "CLYDE_GEMINI_HOME":
			old, exists := os.LookupEnv(key)
			if exists {
				previous[key] = &old
			} else {
				previous[key] = nil
			}

			t.Setenv(key, value)
		}
	}

	return func() {
		t.Helper()

		for key, value := range previous {
			var err error
			if value == nil {
				err = os.Unsetenv(key)
			} else {
				err = os.Setenv(key, *value)
			}

			if err != nil {
				t.Errorf("restore fixture environment variable %s: %v", key, err)
			}
		}
	}
}

func (d *localProofDaemon) status(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), localProofCommandTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, d.binaryPath, "daemon", "status")
	command.Env = d.environment
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("clyde daemon status: %v\n%s", err, output)
	}

	return string(output)
}

func (d *localProofDaemon) statusInProcess(t *testing.T) string {
	t.Helper()
	restore := useProofProviderEnvironment(t, d.environment)
	defer restore()
	output, err := testcommand.Run(t.Context(), "daemon", "status")
	if err != nil {
		t.Fatalf("run daemon status: %v\n%s", err, output)
	}

	return string(output)
}

func (d *localProofDaemon) config(t *testing.T) string {
	t.Helper()
	path := filepath.Join(d.roots.Config, "clyde", "config.toml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read sandbox config %s: %v", path, err)
	}

	return string(content)
}

func (d *localProofDaemon) searchCLI(
	request localProofSearchRequest,
) (localProofSearchOutput, error) {
	var empty localProofSearchOutput
	arguments := []string{"--output-format", "json", "conversation", "search"}
	if request.ConversationID != "" {
		arguments = append(arguments, request.ConversationID)
	}

	arguments = append(
		arguments,
		"--query",
		request.Query,
		"--limit",
		strconv.Itoa(request.Limit),
		"--offset",
		strconv.Itoa(request.Offset),
	)
	if request.Backend != "" {
		arguments = append(arguments, "--backend", request.Backend)
	}

	if request.MinScore != 0 {
		arguments = append(
			arguments,
			"--min-score",
			strconv.FormatFloat(request.MinScore, 'g', -1, 64),
		)
	}

	if request.Provider != "" {
		arguments = append(arguments, "--provider", request.Provider)
	}

	if request.Workspace != "" {
		arguments = append(arguments, "--workspace", request.Workspace)
	}

	if request.Roles != "" {
		arguments = append(arguments, "--roles", request.Roles)
	}

	if request.After != "" {
		arguments = append(arguments, "--after", request.After)
	}

	if request.Before != "" {
		arguments = append(arguments, "--before", request.Before)
	}

	if request.IncludeArchived {
		arguments = append(arguments, "--include-archived")
	}

	ctx, cancel := context.WithTimeout(context.Background(), localProofCommandTimeout)
	defer cancel()
	stdout, stderr, err := d.runConversationCommand(ctx, arguments...)
	if err != nil {
		return empty, fmt.Errorf("clyde conversation search: %w\n%s%s", err, stdout, stderr)
	}

	var result localProofSearchOutput
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		return empty, fmt.Errorf("decode clyde conversation search output: %w\n%s", err, stdout)
	}

	return result, nil
}

func (d *localProofDaemon) searchMCP(
	request localProofSearchRequest,
) (localProofSearchOutput, error) {
	var empty localProofSearchOutput
	response, err := d.callSearchMCP(request)
	if err != nil {
		return empty, err
	}

	if response.Result.IsError || response.Result.StructuredContent == nil {
		texts := make([]string, 0, len(response.Result.Content))
		for _, content := range response.Result.Content {
			texts = append(texts, content.Text)
		}

		return empty, fmt.Errorf(
			"clyde_search returned a tool error: %s",
			strings.Join(texts, "\n"),
		)
	}

	return *response.Result.StructuredContent, nil
}

// callSearchMCP sends a tool call to the production registry and returns the
// JSON-RPC response with text and structured content.
func (d *localProofDaemon) callSearchMCP(
	request localProofSearchRequest,
) (localProofRPCResponse, error) {
	var empty localProofRPCResponse
	call, err := json.Marshal(localProofRPCRequest{
		JSONRPC: "2.0",
		ID:      localProofSearchRequestID,
		Method:  "tools/call",
		Params:  localProofToolCall{Name: "clyde_search", Arguments: request},
	})
	if err != nil {
		return empty, fmt.Errorf("encode clyde_search call: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), localProofCommandTimeout)
	defer cancel()
	body, err := json.Marshal(localProofMCPServer.HandleMessage(d.controlContext(ctx), call))
	if err != nil {
		return empty, fmt.Errorf("encode clyde_search response: %w", err)
	}

	var response localProofRPCResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return empty, fmt.Errorf("decode clyde_search response: %w", err)
	}

	if response.ID != localProofSearchRequestID {
		return empty, fmt.Errorf("clyde_search returned response id %d", response.ID)
	}

	if response.Error != nil {
		return empty, fmt.Errorf(
			"clyde_search returned JSON-RPC error %d: %s",
			response.Error.Code,
			response.Error.Message,
		)
	}

	if response.Result == nil {
		return empty, errors.New("clyde_search returned no result")
	}

	return response, nil
}

func localProofSearchAll(
	t *testing.T,
	surface localProofSurface,
	requests []localProofSearchRequest,
) []localProofSearchOutput {
	t.Helper()
	results := make([]localProofSearchOutput, len(requests))
	failures := make([]error, len(requests))
	var group sync.WaitGroup

	for position, request := range requests {
		group.Go(func() {
			results[position], failures[position] = surface.search(request)
		})
	}

	group.Wait()

	for position, failure := range failures {
		if failure != nil {
			t.Fatalf("%s search %+v: %v", surface.name, requests[position], failure)
		}
	}

	return results
}
