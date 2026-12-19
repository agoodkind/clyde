# Cursor BYOK contract

Clyde must implement the OpenAI API once for both listeners. Every shared
API change must work on both in the same release. Cursor adds client behavior
to the shared contract. Only Cursor requires the error handling below.

## Listener selection

Clyde must select the contract from the local port that accepted the connection.
Request headers and body fields must never change that choice.

| Client | Adapter setting | Example local endpoint |
| --- | --- | --- |
| Codex and other OpenAI clients | `port` | `http://localhost:11434/v1` |
| Cursor BYOK (bring your own key) | `cursor_ingress_port` | `http://localhost:11435/v1` |

Cursor’s servers call the public HTTPS endpoint. Its tunnel must point to
the Cursor listener. The optional MITM proxy observes connections from the
desktop app and does not select the BYOK contract.

## Required OpenAI fields

Both listeners must populate every applicable OpenAI field for model discovery,
Chat Completions, Responses and legacy Completions. Preserve model creation
times, reasoning items, tool calls and usage in ordinary and streaming replies.
Never replace a reported count with zero or invent a missing measurement.

For example, both listeners must report the same token counts under `usage`
when the provider returns the following measurements.

| Measurement | Chat Completions | Responses | Example tokens |
| --- | --- | --- | ---: |
| Reasoning | `completion_tokens_details.reasoning_tokens` | `output_tokens_details.reasoning_tokens` | 7 |
| Cache reads | `prompt_tokens_details.cached_tokens` | `input_tokens_details.cached_tokens` | 3 |
| Cache writes | `prompt_tokens_details.cache_write_tokens` | `input_tokens_details.cache_write_tokens` | 2 |

Include [reasoning tokens](https://developers.openai.com/api/docs/guides/reasoning)
in output tokens and [cache reads and writes](https://developers.openai.com/api/docs/guides/prompt-caching)
in input tokens. Do not add these details to the totals again.

## Required Cursor additions

| Behavior | What Cursor must retain |
| --- | --- |
| Reasoning input | Accept both `{"reasoning":"high"}` and `{"reasoning":{"effort":"high"}}` in Chat Completions. Reject conflicting efforts. |
| Thinking display | Preserve structured reasoning even when Markdown thinking blocks are off. |
| Streaming | Send the final Chat usage chunk even without an explicit request. Keep compatibility warnings for omitted fields and tools. |
| Identity | Preserve workspace, conversation, branch and generation IDs across turns. |
| Replay and tools | Preserve reply metadata, tool call and result pairing, and the patch formats below. |

## Model routing

Clyde resolves Cursor model requests through the declarative adapter catalog.
An exact catalog ID or alias wins before any wildcard route.

The reference configuration claims `gpt-*` for Codex and `claude-*` for
Anthropic on the Cursor ingress surface. These claims come from ordered
`[[adapter.model_routes]]` rules, not compiled prefix checks. A wildcard match
preserves the requested model for the selected provider.

Wildcard matches route immediately but never appear in `/v1/models`. Cursor
sees the exact catalog IDs and aliases that the configuration advertises, plus
the Claude account models that Clyde reads from the Anthropic Models API.

Clyde rejects routes to disabled providers before publishing the catalog.
Once a route matches, Clyde must not retry with another provider. If resolution
fails, the Cursor listener must return a model error under the Cursor error
contract. See [adapter model routing](adapter/overview.md) for resolution order.

## Combined request lifecycle

With the optional proxy enabled, a Cursor chat uses both connections.

```mermaid
flowchart LR
  app["Cursor app"] --> mitm["Clyde MITM proxy (localhost)"]
  mitm --> servers["Cursor servers"]
  servers --> cf["Cloudflare"]
  cf --> ingress["Clyde Cursor BYOK listener"]
  ingress --> provider["Model provider"]
  provider --> ingress
  ingress --> cf
  cf --> servers
  servers --> mitm
  mitm --> app
```

## Cursor BYOK tool bridge

The resolved Cursor model selects the `apply_patch` representation. This keeps
the native GPT and `clyde-codex-*` contracts separate while ordinary function
calls remain on the existing argument path.

`clyde-codex-*` routes preserve the established JSON contract. Clyde streams a
single JSON object with an `input` field and JSON-escapes each patch fragment.

Native GPT routes preserve the exact freeform patch text that Codex returns.
Clyde rejects an invalid freeform translation instead of replacing it with an
empty object or repairing the patch.

Cursor-visible tool call IDs remain unchanged. Clyde creates a bounded,
deterministic ID only for Codex egress when Cursor supplies an ID longer than
Codex accepts. The paired Codex tool output uses that same projected ID.

The capture store preserves raw `BidiAppend` transport bytes as the forensic
record. Linked decoded rows retain the protobuf field tree, recognized hex
envelope, semantic tool fields, ordering, correlation identifiers, and an
explicit decode error when the body cannot be decoded. The decoded record does
not replace the raw body.

## Reply metadata

Clyde stores Cursor BYOK reply metadata in the private SQLite database
`adapter/cursor/replay.db` under its state directory. Each reply includes one
HTML comment with the conversation ID and reply ID. Cursor displays warnings
and any thinking blockquotes Clyde sends as Markdown.

When Cursor sends a reply back, Clyde checks its text and tool calls before
restoring provider metadata. Clyde uses the readable history if the saved
record is missing or the reply changed. When Cursor returns only tool calls,
Clyde looks up the reply by an exact, unique match on those calls. When an
older reply still contains provider metadata in HTML comments, Clyde imports
that metadata when Cursor resends the reply.

## Error boundary

Cursor can hide a provider’s message behind a generic rate-limit notice
when it receives HTTP 429 or a server error. Before sending headers, Clyde
must return **HTTP 400 for every Cursor BYOK error**, including local errors
and direct forwarding failures. Use `invalid_request_error` and a specific
code. Upstream failures require a typed `upstream_*` code.

The standard OpenAI listener must preserve the upstream status, message and
retry guidance. These examples show the required HTTP status on each listener.

| Failure | Standard OpenAI | Cursor BYOK |
| --- | ---: | ---: |
| Invalid credentials | 401 | 400 |
| Permission denied | 403 | 400 |
| Unknown model | 404 | 400 |
| Rate limit | 429 | 400 |
| Server unavailable | 503 | 400 |
| Anthropic capacity limit | 529 | 400 |

For example, if the provider requests a 30-second delay, Cursor must receive
a readable explanation.

```json
{
  "error": {
    "type": "invalid_request_error",
    "code": "upstream_rate_limited",
    "message": "The provider limits the number of requests. Retry in 30 seconds."
  }
}
```

Cursor also checks the message text. When Anthropic returned
`overloaded_error: Overloaded`, Cursor displayed “User Provided API Key Rate
Limit Exceeded” even with HTTP 400. For a capacity error, explain that
Anthropic’s servers are temporarily busy and ask the user to retry shortly.
Use the same wording if the failure occurs during a stream.

Once Clyde starts a stream, it cannot change the HTTP status. Clyde must
end the stream with the endpoint’s error event and include the listener’s
error details. It must never report success after a failure.

## Related documentation

- [Cursor MITM setup](cursor-mitm-setup.md)
- [Desktop proxy configuration](https://github.com/agoodkind/desktop-via-clyde)
