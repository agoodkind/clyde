# Adapter Compatibility Warnings

On the Cursor BYOK listener, the generic Responses projection forwards what the
resolved provider can honor and warns for every request field it drops or
overrides. The Cursor listener does not reject a `/v1/responses` request for a
field or tool type that the backend cannot use.

The generic OpenAI listener reads the same field catalog and rejects those
fields instead of warning. The [OpenAI conformance matrix](openai-conformance.md)
records that contract.

## Local CLI predictions

With `transport = "cli"`, Clyde asks the local CLI for one prediction per
request. The client controls the conversation and decides which tools to
run. For example, if the model requests `read_file`, Clyde returns the call
and ends the request. The next request must include the previous messages,
the call and its result. A conversation ID alone cannot restore that history.

Clyde can reuse a temporary conversation when a stable client identifier
or a verified reply reference identifies the chat. The client still supplies
the full history. If that history matches the previous exchange exactly,
Clyde sends only the new user message. A string and a list of plain text
parts match when the text is identical, including whitespace. For example,
`"a b"` matches two text parts containing `"a "` and `"b"`.

Edits, changed instructions or tools, and interrupted turns require a fresh
conversation. When a model requests a tool, Clyde closes the conversation
and rebuilds it from the client's next request. A restart also clears the
cache. Each provider keeps up to 128 idle conversations and retires the
least recently used one first.

Clyde creates a private data directory for each worker outside the normal
conversation stores. This keeps prediction copies out of the conversation
index. Remove `app_data_dir` and storage overrides in `args` before starting
a CLI worker. Clyde removes its temporary directories when workers stop
and checks for abandoned directories when starting another worker.

For both providers, `max_workers` limits how many CLI processes Clyde starts.
Requests can share a process. Each request reads its own notifications in
order. If its queue fills, Clyde fails that request and continues to process
other replies.

If a client cancels a request during a write, the worker may have received
an incomplete message. Clyde closes that connection and replaces the worker
on the next request. A cancellation while waiting to write leaves the
connection available.

Both transports support Cursor reply replay. When Cursor includes a reply
reference, Clyde can restore the associated reasoning metadata without
resuming a CLI session.

The Codex driver uses ephemeral threads. It requires
an app-server that confirms `isolatedDynamicTools` before it submits the
history. Clyde uses the selected Codex login and disables built-in tools.
The driver exposes freeform tools as functions with a text input. A grammar
in the tool instructions guides the model but cannot enforce the syntax.

Clyde translates native Codex requests in CLI mode. It can reuse encrypted
history items from the request. It cannot generate a new encrypted
compaction checkpoint or preserve arbitrary request fields byte for byte.
If the CLI fails, Clyde reports the failure to the client.

## Native Codex boundary

Clyde normally checks each field in a `/v1/responses` request against the
target provider's capabilities. Each listener either warns about unsupported
fields or rejects the request.

When the Codex CLI sends a `/v1/responses` request to a Codex model, it relies on Codex-specific fields, tools, and identifiers that normal field projection would drop or reject. To preserve those Codex features while still managing authentication and logging, Clyde skips field projection and forwards the raw request body directly to ChatGPT's Codex backend using Clyde's configured ChatGPT Codex OAuth token and account identity.

Clyde uses native forwarding when all of these conditions apply.

- The Codex transport uses `upstream`.
- The request includes a valid `X-Codex-Turn-Metadata` header.
- The top-level `model` field resolves to Codex.

How Clyde handles forwarded requests:

- Clyde forwards request fields, unknown fields, tools, and identifiers unchanged.
- Clyde does not emit compatibility warnings.
- Clyde replaces inbound credentials with Clyde's configured ChatGPT Codex OAuth token and account identity.

How Clyde handles forwarded responses:

- Generic OpenAI listener keeps upstream error statuses and bodies unchanged.
- Cursor BYOK listener ([error boundary](../cursor.md#error-boundary)) converts failed responses to HTTP 400 before HTTP headers.
- Successful response bytes stay unchanged except when Clyde's opt-in `reorient_summary_injection` updates the final assistant summary during v1 compaction. See [reorient delivery overview](../reorient/overview.md) for Clyde's optional reorient behavior on Claude and Codex.

Native compaction implementations use separate protocol handlers, and unknown
implementations pass through unchanged. The encrypted response for
`responses_compaction_v2` remains byte-identical, while the approved recovery
flow may trim the compaction request and mutate a later regular response. A
wire-equivalent Codex 0.151.0 probe preserved the encrypted item but discarded
the added plaintext assistant item. Activating
v2 transcript recovery relies on Clyde's process-local staging window and a
reviewed production handler.

Invalid metadata and non-Codex models stay on the generic projection path. The
field and tool rules below apply to that path.

## Codex account limits

An authenticated [account usage request](openai-conformance.md#account-usage)
on a listener with only `codex` enabled reads the login for that port.
Clyde obtains the account ID and access token together. A header or query
parameter cannot select another login.

Clyde identifies the five-hour and weekly limits by their duration. For
example, when Codex reports only a weekly window with 52% used, Clyde
returns `primary: null` and sets `secondary.usedPercent` to 52. Concurrent
requests for the same account and credentials share one lookup. Clyde
reuses a successful reading for up to one minute or until a window resets,
whichever comes first.

## Warning contract

A warning is a typed `CompatibilityWarning` with four fields: `code`, `param`,
`disposition`, and `message`. The `code` is `field_omitted`, `field_overridden`,
or `tool_unsupported`. The `param` is the request field name, such as
`temperature` or `tools`. The `disposition` is `omitted` or `overridden`. The
`message` is a generic sentence that never carries a request value, a prompt, or
a credential.

The adapter surfaces the same warnings on three surfaces:

- Repeated `X-Clyde-Warning` response headers, one compact JSON object per
  warning.
- The `clyde.warnings` array on the non-streaming Responses response object,
  which is present only when there is at least one warning.
- The first streaming frame, where the warnings ride on the `clyde.warnings`
  array of the `response.created` and `response.in_progress` snapshots. The
  terminal `response.completed` object stays warning free.

Warnings appear in a fixed request-field order, dedupe by code and param, and
cap at 32 entries and 8 KiB of summed header bytes. The order and caps are
deterministic so the same request always yields the same warning list.

The [`internal/adapter/compat`](../../internal/adapter/compat/compat.go)
package computes the set and owns the ordering, dedupe, and cap rules. The
[compat tests](../../internal/adapter/compat/compat_test.go) enforce the
contract, and
[`server_responses_compat_test.go`](../../internal/adapter/server_responses_compat_test.go)
covers the header, object, and stream surfaces end to end.

## Per-provider field dispositions

Each backend reads its own column of the field catalog. Codex, Anthropic, and
Antigravity drop or override different fields, and the Claude backend shares the
Anthropic column. The passthrough backend forwards every field unchanged and
warns for nothing.

| Request field | Codex | Anthropic | Antigravity |
| --- | --- | --- | --- |
| `max_output_tokens` | omit and warn | carry through | carry through |
| `temperature` | omit and warn | carry through | carry through |
| `top_p` | omit and warn | carry through | carry through |
| `stop` | omit and warn | carry through | carry through |
| `store` | override to false and warn | omit and warn | omit and warn |
| `include` | carry through | omit and warn | partial (`reasoning.encrypted_content`) |
| `service_tier` | carry through | omit and warn | omit and warn |
| `truncation` | omit and warn | omit and warn | omit and warn |
| `prompt_cache_retention` | omit and warn | omit and warn | omit and warn |

The Anthropic backend carries `temperature`, `top_p`, and `stop` through by
translating them into the Messages request, clamping `temperature` to
Anthropic's `[0,1]` range and mapping `stop` onto `stop_sequences`. A field the
client omits leaves the request unchanged. The
[catalog](../../internal/adapter/compat/catalog.go) is the source of truth for
each field's disposition.

A field warns only when the request actually carries it. An absent field and an
explicit `null` both suppress the warning, while a zero, `false`, or empty value
still warns.

When a provider runs over a local CLI transport (`transport = "cli"`), Clyde
reads the driver's declared `Capabilities` and merges additional compatibility
warnings on the Cursor BYOK listener for unsupported sampling, output-cap, and
`tool_choice` fields. On the generic OpenAI listener, those same capability
gaps return HTTP 400 with `unsupported_parameter`.

## Response tools projection

Both listeners accept function tools organized in namespaces. Providers such as Anthropic Messages API and Chat Completions endpoints accept only one flat `name` string per tool and do not support nested namespace objects. When projecting to those providers, Clyde translates names automatically:

- Clyde combines each namespace and function pair into one stable flat name.
- Clyde prepends any namespace `description` to the function `description`.
- Clyde restores the original namespace and function name in the response.
- Clyde pairs each tool result with its original `call_id`.

Example `/v1/responses` tool sent by a client:

```json
{
  "type": "namespace",
  "name": "github",
  "description": "GitHub tools",
  "tools": [
    {
      "type": "function",
      "name": "list_issues",
      "description": "List repository issues"
    }
  ]
}
```

Example flattened tool Clyde sends to Anthropic or a Chat Completions provider:

```json
{
  "type": "function",
  "function": {
    "name": "ns_<hash>_list_issues",
    "description": "GitHub tools List repository issues"
  }
}
```

When the provider calls `ns_<hash>_list_issues`, Clyde restores `"namespace": "github"` and `"name": "list_issues"` in the response returned to the client.

On the Cursor listener, a `/v1/responses` request with non-function tools in
its `tools` array sends the function tools, drops the rest, and warns with code
`tool_unsupported` rather than rejecting the whole request. OpenAI built-in tools such as
web_search, file_search, computer_use, and mcp, plus custom tools, are the
dropped types. The
[`responses_tools.go`](../../internal/adapter/openai/responses_tools.go)
splitter classifies the tools, and its
[tests](../../internal/adapter/openai/responses_tools_test.go) pin the
keep-and-warn behavior.
