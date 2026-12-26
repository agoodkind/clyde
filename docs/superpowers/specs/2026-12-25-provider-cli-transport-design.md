# Generic Provider-CLI Transport Design

- **Issue:** `CLYDE-867`
- **Date:** 2026-12-25
- **Status:** Approved

## Goal and purpose

Clyde routes provider requests directly to upstream cloud HTTP and WebSocket endpoints today. This design adds a provider-neutral CLI transport boundary so any configured provider can instead execute requests through its official local CLI, selected in `config.toml`. Antigravity (`agy acp`) is the first driver, and future drivers such as `codex app-server` and `claude` plug into the same boundary without leaking vendor CLI protocol types into `internal/adapter/`.

## Non-goals

- Implementing `codex app-server` or `claude` CLI drivers in this milestone.
- Allowing `agy` to execute its built-in filesystem or shell tools on behalf of Cursor or Codex callers.
- Removing or replacing the existing direct upstream Code Assist HTTP backend (which remains the default `transport = "upstream"`).

## Failure outcomes

- A built-in `agy` tool runs on the host filesystem or shell when a caller like Cursor or Codex expects Clyde to return OpenAI `tool_calls`.
- Provider CLI wire types (`agy acp` JSON-RPC envelopes, ACP session IDs, or `codex app-server` payloads) are imported by `internal/adapter/` outside composition-root registration.
- Child CLI processes survive daemon reload or shutdown without `livetrack` registration and graceful drain.
- Caller-declared tools fail to round-trip across turns or hang indefinitely after a client disconnect or daemon reload.

## Constraints

- Generic Boundary (`AGENTS.md`): `internal/adapter/clitransport` imports zero provider packages; each provider package implements and registers its own CLI driver.
- Tracked Long-Lived Work (`AGENTS.md`): all CLI child processes, stdio pipes, and loopback MCP HTTP servers register with `internal/livetrack` via `livetrack.Attach`.
- Networking (`AGENTS.md`): loopback MCP listeners bind IPv6 loopback `[::1]:0` (`localhost`) only; never `127.0.0.1` or wildcard binds.
- Type Hygiene (`AGENTS.md`): all JSON-RPC, MCP, ACP, and config payloads use named Go structs with typed fields; no `any`, `interface{}`, or `map[string]any` in production code.
- Error Boundary (`AGENTS.md`): all CLI failures map to typed adapter errors so the generic OpenAI listener returns HTTP 502/503/4xx and the Cursor BYOK listener returns HTTP 400 `invalid_request_error`.

## Approaches considered

1. **Persistent `agy acp` stdio worker with a loopback HTTP MCP tool bridge (Chosen by user).**
   - `agy 1.6.4` advertises `Antigravity ACP Server` (`protocolVersion: 1`) with `sessionCapabilities` (`load`, `resume`, `fork`, `list`, `close`), `promptCapabilities` (`image`, `audio`, `embeddedContext`), `mcpCapabilities.http: true`, and `_meta.antigravity` (`systemPrompt.append: true`, `turnUsage: true`).
   - Clyde runs a `livetrack`-supervised `agy acp --stdio` worker, disables client `fs` and `terminal` capabilities, denies non-bridged `session/request_permission` calls, and attaches an ephemeral loopback HTTP MCP server (`mcpServers`) advertising the caller's exact `tools`.
   - When `agy` invokes a bridged MCP tool, Clyde emits OpenAI `ToolCallDelta` events, closes the caller's HTTP response with `finish_reason: "tool_calls"`, and parks the MCP tool response until the caller's next turn supplies the matching tool output.
   - If the daemon reloads between a tool call and its result, the new generation opens a fresh ACP session and replays the conversation history.
   - Tradeoff: fields `agy acp` does not expose (such as `temperature` or `top_p`) route through `compat` (rejected with HTTP 400 on generic OpenAI, warned via `X-Clyde-Warning` on Cursor BYOK).
2. **Per-request `agy -p --input-format stream-json --output-format stream-json` subprocess (Rejected).**
   - Spawns a fresh `agy` process on every HTTP turn and parses NDJSON events.
   - Rejected because per-turn process startup adds latency and `agy -p` lacks a native MCP pause-and-resume hook for caller-owned tool loops.

## Architecture

### Package layout

- `internal/adapter/clitransport/` (provider-neutral):
  - `Driver` interface (`ProviderID()`, `Execute(ctx, req, writer) (provider.Result, error)`, `Capabilities() Capabilities`, `Close(ctx) error`).
  - `Registry` for provider registration at startup.
  - `Supervisor` managing `livetrack`-registered child processes, stdin/stdout JSON-RPC transport, crash detection, and graceful drain on daemon reload/shutdown.
  - `ToolBridge` loopback HTTP MCP server (`[::1]:0`) serving caller-declared OpenAI `tools` (`tools/list`, `tools/call`) with turn-level pause/resume and cancellation.
- `internal/config/clitransport.go` and `internal/config/antigravity.go`:
  - `AdapterTransportMode` enum (`"upstream"` default, `"cli"`).
  - `AdapterCLITransportConfig` struct (`binary`, `args`, `app_data_dir`, `turn_timeout`, `tool_wait_timeout`, `max_workers`).
  - Added to `AdapterAntigravity` (`Transport`, `CLI`) and ready for future `AdapterCodex` / `AdapterAnthropic`.
- `internal/adapter/antigravity/clidriver/`:
  - `Driver` implementing `clitransport.Driver` on top of `agy acp --stdio`.
  - Typed ACP JSON-RPC messages (`initialize`, `authenticate`, `session/new`, `session/resume`, `session/fork`, `session/set_config_option`, `session/prompt`, `session/update`, `session/request_permission`).
  - Session table mapping Clyde conversation IDs to ACP session IDs and active `ToolBridge` instances.
  - Full OpenAI field mapper and `compat` capability reporting.

### Complete OpenAI-to-`agy acp` field mapping

| OpenAI / Responses field | `agy acp` handling |
| --- | --- |
| `model` | Mapped to ACP session model config option |
| `reasoning.effort` / `reasoning_effort` | Mapped to ACP effort config option |
| `instructions`, `system`, `developer` | Passed via `_meta.antigravity.systemPrompt` (`append: true`) |
| `messages` / `input` (text, base64 `image_url`, `audio`) | Mapped to ACP `session/prompt` content blocks |
| `tools` (function, custom, namespaced) | Exposed via loopback HTTP MCP server in `session/new` `mcpServers` |
| `tool_calls` and `tool` / `function_call_output` | Bridged MCP call pauses and returns OpenAI `tool_calls`; next turn delivers tool output as the MCP response |
| `stream` | ACP `session/update` notifications mapped to Clyde `render.Event` (text, thinking, tool calls, `turnUsage`) |
| Conversation identity (`conversation_id` / `sessionId`) | Mapped to ACP `session/new`, `session/resume`, `session/fork`, `session/close` |
| Unsupported fields (`temperature`, `top_p`, `stop`, `max_output_tokens`, `presence_penalty`, `frequency_penalty`, `logit_bias`, `seed`, `logprobs`, `top_logprobs`, `n > 1`) | Reported via `compat` (HTTP 400 on generic OpenAI listener, `X-Clyde-Warning` on Cursor BYOK listener) |

## Builder-owned decisions

- Exact internal JSON-RPC framing buffer sizes and stderr log truncation limits in `clitransport.Supervisor`.
- Exact MCP session token header / path prefix used to authenticate loopback HTTP requests between `agy acp` and Clyde's `ToolBridge`.
- Unit test mock ACP server implementation under `internal/adapter/antigravity/clidriver/`.
