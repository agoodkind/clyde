# Generic Provider-CLI Transport Implementation Plan

> Use `subagent-driven-development` or `executing-plans` to implement the plan task by task. Track steps with checkbox syntax (`- [ ]`).

**Goal:** Route configured providers through their official local CLI behind a provider-neutral `clitransport` boundary, with Antigravity (`agy acp`) as the first driver supporting full OpenAI field mapping and bridged caller-owned tools.

**Architecture:** A provider-neutral package `internal/adapter/clitransport` owns the `Driver` interface, `livetrack`-registered process supervisor, and loopback HTTP MCP `ToolBridge`. Provider packages (starting with `internal/adapter/antigravity/clidriver`) implement `Driver` using typed ACP JSON-RPC payloads and register at startup, keeping vendor CLI protocol types out of `internal/adapter/`.

**Tech Stack:** Go 1.27, `internal/livetrack`, `internal/adapter/provider`, `internal/adapter/compat`, `internal/config`, ACP JSON-RPC over stdio, loopback HTTP MCP (`[::1]:0`).

**Spec:** [2026-12-25-provider-cli-transport-design.md](../specs/2026-12-25-provider-cli-transport-design.md)

**Tracker:** `CLYDE-867`

## Global Constraints

- Follow `AGENTS.md` Generic Boundary: `internal/adapter/clitransport` and `internal/adapter/` must never import vendor CLI wire types outside composition-root registration.
- Register every long-lived child process and loopback HTTP MCP server with `internal/livetrack` via `livetrack.Attach`.
- Bind loopback HTTP listeners only on `[::1]:0` (`localhost`); never bind `127.0.0.1` or `0.0.0.0`.
- Use strict typed Go structs for all JSON-RPC, MCP, ACP, and config payloads; do not introduce `any`, `interface{}`, or `map[string]any`.
- Keep all source files under 1,000 lines (`revive` file-length-limit) and pass `make build` and `go test -race ./internal/adapter/...`.

## Pull Request Boundaries

Split into two stacked pull requests using `gh-stack` so reviewers can verify the provider-neutral boundary before the `agy acp` implementation:

| Layer | Branch | Parent | Tasks | Verification |
| --- | --- | --- | --- | --- |
| PR 1 | `feat/provider-cli-boundary` | `main` | Tasks 1–3 (`config`, `clitransport` core + `livetrack` supervisor, loopback `ToolBridge`) | `go test -race ./internal/config/... ./internal/adapter/clitransport/...` and `make build` |
| PR 2 | `feat/antigravity-agy-cli-driver` | `feat/provider-cli-boundary` | Tasks 4–7 (`agy acp` typed protocol & driver, field mapping + `compat`, adapter wiring, end-to-end tests + docs) | `go test -race ./internal/adapter/...` and `make build` |

## Review Focus

- Caller sends a tool result after a daemon reload where no paused MCP call exists: `agy` driver must start a fresh ACP session and replay full conversation history without hanging or erroring (verified in Task 5).
- `agy acp` requests permission for a built-in host tool (`fs` or `terminal`): driver must reject non-bridged `session/request_permission` requests and never execute host commands (verified in Task 4).
- Caller cancels the HTTP request while a bridged MCP tool call is parked: `ToolBridge` must unblock the parked MCP handler with a cancellation error and release all `livetrack` handles (verified in Task 3).
- `agy acp` exits unexpectedly mid-turn or before response headers: supervisor removes the dead worker from `livetrack` and returns a typed `upstream_unavailable` error mapped to HTTP 503 on OpenAI and HTTP 400 on Cursor (verified in Tasks 2 and 6).
- Model emits two parallel tool calls in one turn: `ToolBridge` collects both calls, returns both in one OpenAI response, and resumes the ACP turn only when both matching tool results arrive on the next turn (verified in Task 3 and Task 5).

---

### Task 1: Add provider transport mode and CLI config types

**Files:**
- Create: `internal/config/clitransport.go`
- Create: `internal/config/clitransport_test.go`
- Modify: `internal/config/antigravity.go`

**Interfaces:**
- Produces:
  - `type AdapterTransportMode string` (`AdapterTransportUpstream = "upstream"`, `AdapterTransportCLI = "cli"`)
  - `type AdapterCLITransportConfig struct` (`Binary string`, `Args []string`, `AppDataDir string`, `TurnTimeout Duration`, `ToolWaitTimeout Duration`, `MaxWorkers int`)
  - `func (c AdapterCLITransportConfig) ResolvedTurnTimeout() time.Duration`
  - `func (c AdapterCLITransportConfig) ResolvedToolWaitTimeout() time.Duration`
  - `AdapterAntigravity.Transport` and `AdapterAntigravity.CLI` fields with `ResolvedTransport() AdapterTransportMode`.

- [ ] **Step 1: Define `AdapterTransportMode` and `AdapterCLITransportConfig` in `internal/config/clitransport.go`**

Validate that `Transport` accepts `""`, `"upstream"`, or `"cli"` and rejects unknown values with a clear error naming the invalid mode. Default `TurnTimeout` to `120s`, `ToolWaitTimeout` to `5m`, and `MaxWorkers` to `1`.

- [ ] **Step 2: Wire `Transport` and `CLI` onto `AdapterAntigravity` in `internal/config/antigravity.go`**

Add `Transport AdapterTransportMode` (`toml:"transport,omitempty"`) and `CLI AdapterCLITransportConfig` (`toml:"cli,omitempty"`), plus `ResolvedTransport()`.

- [ ] **Step 3: Add config parsing and validation tests in `internal/config/clitransport_test.go`**

Verify default `"upstream"`, explicit `"cli"` with custom binary/args/timeouts, and loud rejection of invalid transport modes.

- [ ] **Step 4: Verify and commit**

Run: `go test -race ./internal/config/...`
Expected: PASS.

---

### Task 2: Create provider-neutral `clitransport` boundary and `livetrack` process supervisor

**Files:**
- Create: `internal/adapter/clitransport/doc.go`
- Create: `internal/adapter/clitransport/driver.go`
- Create: `internal/adapter/clitransport/supervisor.go`
- Create: `internal/adapter/clitransport/supervisor_test.go`

**Interfaces:**
- Consumes: `internal/adapter/provider`, `internal/adapter/resolver`, `internal/livetrack`, `internal/config`
- Produces:
  - `type Driver interface { ProviderID() resolver.ProviderID; Execute(ctx context.Context, req resolver.ResolvedRequest, writer provider.EventWriter) (provider.Result, error); Close(ctx context.Context) error }`
  - `type ProcessMeta struct { Provider string; Binary string; PID int }` (implements `livetrack.Meta`)
  - `type Supervisor struct` with `NewSupervisor(group *livetrack.Group, log *slog.Logger) *Supervisor`, `Spawn(ctx context.Context, spec ProcessSpec) (*ManagedProcess, error)`, and graceful shutdown via `livetrack.Group.Quiesce`.

- [ ] **Step 1: Define `Driver`, `Capabilities`, and `Registry` in `internal/adapter/clitransport/driver.go`**

Ensure zero imports of any provider package.

- [ ] **Step 2: Implement `Supervisor` and `ManagedProcess` in `internal/adapter/clitransport/supervisor.go`**

Attach to `livetrack.Group` via `livetrack.Attach`. Track child stdin/stdout pipes, bounded stderr ring buffer for diagnostics, process exit notification channel, and `Close()` terminating the child process cleanly (SIGTERM then SIGKILL fallback).

- [ ] **Step 3: Add `supervisor_test.go` covering spawn, crash detection, and `livetrack.Group.Quiesce` drain**

Use a small Go test helper subprocess (invoking `os.Args[0]` with `-test.run=TestHelperProcess`) to test normal exit, unexpected crash, and `Quiesce` termination with `-race`.

- [ ] **Step 4: Verify and commit**

Run: `go test -race ./internal/adapter/clitransport/...`
Expected: PASS.

---

### Task 3: Implement loopback HTTP MCP `ToolBridge` for caller-owned tools

**Files:**
- Create: `internal/adapter/clitransport/tool_bridge.go`
- Create: `internal/adapter/clitransport/tool_bridge_test.go`

**Interfaces:**
- Consumes: `internal/adapter/openai.Tool`, `internal/livetrack`
- Produces:
  - `type BridgedToolCall struct { ID string; Name string; Arguments json.RawMessage }`
  - `type ToolBridge struct` with:
    - `NewToolBridge(group *livetrack.Group, tools []openai.Tool, waitTimeout time.Duration) (*ToolBridge, error)`
    - `EndpointURL() string` (returns `http://[::1]:<port>/mcp` with per-bridge bearer secret)
    - `AuthToken() string`
    - `NextTurnCalls(ctx context.Context) ([]BridgedToolCall, error)`
    - `DeliverToolResults(results map[string]string) error`
    - `CancelPending(reason error)`
    - `Close(ctx context.Context) error`

- [ ] **Step 1: Implement `ToolBridge` HTTP MCP server in `internal/adapter/clitransport/tool_bridge.go`**

Bind `[::1]:0`, register listener/server with `livetrack.Attach`, require matching `Authorization: Bearer <token>`, handle typed JSON-RPC MCP methods (`initialize`, `tools/list`, `tools/call`), and park `tools/call` handlers until `DeliverToolResults`, `CancelPending`, context cancellation, or `waitTimeout`.

- [ ] **Step 2: Add `tool_bridge_test.go` covering single tool call, parallel tool calls, timeout, and caller cancellation**

Assert that two concurrent `tools/call` HTTP requests both unblock only when both results are delivered, and that `CancelPending` unblocks parked handlers without goroutine leaks.

- [ ] **Step 3: Verify and commit**

Run: `go test -race ./internal/adapter/clitransport/...`
Expected: PASS.

---

### Task 4: Implement typed `agy acp` JSON-RPC client and permission guard

**Files:**
- Create: `internal/adapter/antigravity/clidriver/acp_wire.go`
- Create: `internal/adapter/antigravity/clidriver/acp_client.go`
- Create: `internal/adapter/antigravity/clidriver/acp_client_test.go`

**Interfaces:**
- Consumes: `internal/adapter/clitransport.Supervisor`, `internal/adapter/clitransport.ManagedProcess`
- Produces:
  - Typed ACP structs for `initialize`, `authenticate`, `session/new`, `session/resume`, `session/fork`, `session/set_config_option`, `session/prompt`, `session/update`, and `session/request_permission`.
  - `type ACPClient struct` with `Initialize`, `Authenticate`, `NewSession`, `ResumeSession`, `SetConfigOption`, `Prompt`, and `Close`.

- [ ] **Step 1: Define typed ACP wire structs in `acp_wire.go`**

Model `InitializeParams` (with `fs: {readTextFile: false, writeTextFile: false}`, `terminal: false`), `SessionNewParams` (with `mcpServers` HTTP entries and `_meta.antigravity.systemPrompt`), `SessionPromptParams` (text, image, audio content blocks), `SessionUpdateNotification` (text, thought, tool call, `turnUsage`), and `PermissionRequestParams`.

- [ ] **Step 2: Implement `ACPClient` JSON-RPC stdio multiplexer in `acp_client.go`**

Handle bidirectional JSON-RPC over stdin/stdout: correlate client requests by ID, dispatch `session/update` notifications to the active turn callback, and answer incoming `session/request_permission` requests by approving only Clyde's bridged MCP server tools and rejecting all built-in host tools.

- [ ] **Step 3: Add `acp_client_test.go` with an in-memory mock ACP peer**

Verify `initialize` -> `authenticate` -> `session/new`, built-in tool permission rejection, bridged MCP tool approval, and crash cleanup.

- [ ] **Step 4: Verify and commit**

Run: `go test -race ./internal/adapter/antigravity/clidriver/...`
Expected: PASS.

---

### Task 5: Implement Antigravity `agy acp` `clitransport.Driver` with session tracking and reload fallback

**Files:**
- Create: `internal/adapter/antigravity/clidriver/driver.go`
- Create: `internal/adapter/antigravity/clidriver/field_map.go`
- Create: `internal/adapter/antigravity/clidriver/driver_test.go`

**Interfaces:**
- Consumes: `clitransport.Supervisor`, `clitransport.ToolBridge`, `ACPClient`, `adapter/resolver.ResolvedRequest`, `adapter/provider.EventWriter`
- Produces:
  - `func NewDriver(deps DriverDeps) (*Driver, error)` implementing `clitransport.Driver` and `provider.Provider`.

- [ ] **Step 1: Implement OpenAI-to-ACP field mapping in `field_map.go`**

Map `model`, `reasoning.effort`, `instructions`/`system`/`developer` prompts, `messages`/`input` (text, base64 `image_url`, `audio`), and `tools` into ACP requests, and map `session/update` text/thinking/tool/usage notifications into `render.Event` and `provider.Result`.

- [ ] **Step 2: Implement `Driver.Execute` in `driver.go`**

Maintain a concurrency-safe map from Clyde conversation ID to active ACP session and `ToolBridge`. When a turn arrives with tool results matching a parked `ToolBridge`, deliver the results and resume streaming. When no parked bridge exists (including after daemon reload), open a new ACP session and replay the full conversation history.

- [ ] **Step 3: Add `driver_test.go` covering multi-turn chat, parallel bridged tools, reload history replay, and crash error mapping**

Verify all five Review Focus scenarios against the mock ACP server.

- [ ] **Step 4: Verify and commit**

Run: `go test -race ./internal/adapter/antigravity/clidriver/...`
Expected: PASS.

---

### Task 6: Wire CLI transport selection into `adapter.Server` and `compat`

**Files:**
- Modify: `internal/adapter/server.go`
- Modify: `internal/adapter/compat/catalog.go`
- Modify: `internal/adapter/compat/chat_catalog.go`
- Modify: `internal/adapter/gemini_dispatch_test.go`

**Interfaces:**
- Consumes: `config.AdapterAntigravity.ResolvedTransport()`, `clidriver.NewDriver`, `clitransport.Supervisor`
- Produces: Adapter startup selects `clidriver.Driver` when `adapter.antigravity.transport == "cli"` and direct `antigravity.Provider` when `"upstream"`.

- [ ] **Step 1: Wire `clitransport.Supervisor` and transport selection in `internal/adapter/server.go`**

Pass the server's `livetrack.Group` into `clitransport.NewSupervisor`. When `cfg.Antigravity.ResolvedTransport() == config.AdapterTransportCLI`, construct `clidriver.NewDriver` and register it under `resolver.ProviderAntigravity`.

- [ ] **Step 2: Ensure CLI-unsupported OpenAI fields surface through `compat` on both listeners**

When Antigravity runs on `cli` transport, reject unsupported fields (`temperature`, `top_p`, `stop`, `max_output_tokens`, etc.) on the generic OpenAI listener with HTTP 400 and emit `X-Clyde-Warning` on the Cursor BYOK listener.

- [ ] **Step 3: Add end-to-end HTTP tests on both OpenAI and Cursor listeners in `internal/adapter/gemini_dispatch_test.go`**

Verify text streaming, thinking, usage, bridged tool call round-trip, and CLI crash error status (HTTP 503 on OpenAI, HTTP 400 `invalid_request_error` on Cursor).

- [ ] **Step 4: Verify and commit**

Run: `go test -race ./internal/adapter/...`
Expected: PASS.

---

### Task 7: Update documentation and run full build verification

**Files:**
- Modify: `docs/adapter/antigravity.md`
- Modify: `docs/adapter/openai-conformance.md`
- Modify: `docs/adapter/compatibility.md`

- [ ] **Step 1: Document `[adapter.antigravity]` `transport = "cli"` and `[adapter.antigravity.cli]` settings in `docs/adapter/antigravity.md`**
- [ ] **Step 2: Document CLI transport field dispositions in `docs/adapter/openai-conformance.md` and `docs/adapter/compatibility.md`**
- [ ] **Step 3: Run full verification**

Run: `go test -race ./internal/config/... ./internal/adapter/... && make build`
Expected: All tests and blocking lint/staticcheck/build checks pass.

- [ ] **Step 4: Commit**

Stage docs and commit on `feat/antigravity-agy-cli-driver`.
