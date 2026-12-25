# Cursor BYOK contract

Clyde runs two separate local HTTP listeners that accept OpenAI-format API requests:

- Generic OpenAI listener (`port`, default `11434`) serves OpenAI-compatible clients such as Codex and routes requests to Codex, Claude, Gemini, or other configured providers. It returns the HTTP status code and error message from each provider. Native Anthropic routes (`/v1/messages` and `/v1/messages/count_tokens`) share `port` with a separate Anthropic envelope.
- Cursor BYOK listener (`cursor_ingress_port`, default `11435`) serves Cursor's bring-your-own-key feature. It exists separately because Cursor requires client-specific behavior and hides real provider error messages behind a generic rate-limit notice when it receives HTTP 429 or a 5xx status.

Both listeners share one implementation of OpenAI API fields. Every shared API change applies to both listeners in the same release. Only Cursor BYOK uses the HTTP 400 error rule.

## Listener selection

Clyde chooses a contract based only on which local port accepted a connection. Request headers and body fields do not change that choice.

Listener ports and example local endpoints:

| Client | Adapter setting | Example local endpoint |
| --- | --- | --- |
| Codex and other OpenAI-compatible clients | `port` | `http://localhost:11434/v1` |
| Cursor BYOK (bring your own key) | `cursor_ingress_port` | `http://localhost:11435/v1` |

Each listener serves a different caller:

- Cursor servers send BYOK requests across the internet to a public HTTPS tunnel targeting `cursor_ingress_port`.
- Codex and other OpenAI-compatible clients send requests directly to `port`.
- An optional MITM proxy observes traffic from the desktop app and does not select a BYOK contract.

Run `clyde status` to check both bound listener addresses. The `X-Clyde-Listener` response header returns `openai` for the generic OpenAI listener or `cursor` for the Cursor BYOK listener.

If Cursor sends requests to `port`, HTTP 429 and 5xx errors cause Cursor to hide real error messages behind a generic rate-limit notice. If Codex or other OpenAI-compatible clients send requests to `cursor_ingress_port`, those clients receive HTTP 400 instead of real HTTP status codes like 401 or 429.

## Combined request lifecycle

With the optional MITM proxy enabled, a single Cursor BYOK chat turn uses both Clyde surfaces in sequence:

```mermaid
flowchart LR
  app["Cursor app"] --> mitm["Clyde MITM proxy (localhost)"]
  mitm --> servers["Cursor servers"]
  servers --> cf["Cloudflare HTTPS tunnel"]
  cf --> ingress["Cursor BYOK listener (cursor_ingress_port)"]
  ingress --> provider["Model provider (Codex, Claude, Gemini)"]
  provider --> ingress
  ingress --> cf
  cf --> servers
  servers --> mitm
  mitm --> app
```

- The MITM proxy runs on `localhost` and captures traffic between the Cursor app and Cursor servers.
- Cursor servers send the BYOK API request through Cloudflare to `cursor_ingress_port`.

## Required OpenAI fields

Both listeners populate every applicable OpenAI field for these endpoints:

- Model discovery (`GET /v1/models` and `GET /v1/models/{model}`)
- Chat Completions (`POST /v1/chat/completions`)
- Responses (`POST /v1/responses`)
- Legacy Completions (`POST /v1/completions`)

Both listeners keep model creation times, reasoning items, tool calls, and token counts in ordinary and streaming replies. Neither listener replaces a reported token count with zero or invents a missing measurement.

Example token field mapping when a provider reports `7` reasoning tokens, `3` cache read tokens, and `2` cache write tokens:

| Measurement | Chat Completions field | Responses field | Example tokens |
| --- | --- | --- | ---: |
| Reasoning | `completion_tokens_details.reasoning_tokens` | `output_tokens_details.reasoning_tokens` | 7 |
| Cache reads | `prompt_tokens_details.cached_tokens` | `input_tokens_details.cached_tokens` | 3 |
| Cache writes | `prompt_tokens_details.cache_write_tokens` | `input_tokens_details.cache_write_tokens` | 2 |

Totals follow OpenAI accounting rules:

- Total output tokens include [reasoning tokens](https://developers.openai.com/api/docs/guides/reasoning).
- Total input tokens include [cache reads and writes](https://developers.openai.com/api/docs/guides/prompt-caching).
- Detail counts do not add to those totals a second time.

## Required Cursor additions

Cursor BYOK keeps these behaviors on top of shared OpenAI fields:

| Behavior | Contract |
| --- | --- |
| Reasoning input | Accepts `{"reasoning":"high"}` and `{"reasoning":{"effort":"high"}}` in Chat Completions. Rejects requests where both disagree on effort. |
| Thinking display | Keeps structured reasoning even when Markdown thinking blocks are off. |
| Streaming | Sends a final Chat Completions usage chunk even when a request omits `include_usage`. Keeps compatibility warnings for omitted fields and tools. |
| Identity | Keeps workspace, conversation, branch, and generation IDs across turns. |
| Replay and tools | Keeps reply metadata, tool call and result pairing, and patch tool formats. |

## Custom formatting and hidden fields

Clyde inserts hidden HTML comments into Cursor BYOK replies to preserve thinking boundaries, provider origin, and replay metadata across turns. Cursor hides HTML comments from the rendered chat view while returning the full message text on subsequent turns.

Example assistant reply containing synthetic thinking markers:

```markdown
<!--clyde-thinking data-ref="rs_phase5_42" data-origin="codex"-->
> **💭 Thinking...**
> Checking existing route definitions before editing.

<!--/clyde-thinking-->

I checked the route definitions and updated the handler.
```

How Clyde stores and restores reply metadata:

- Clyde stores full Cursor BYOK reply metadata in the SQLite database `adapter/cursor/replay.db` under Clyde's state directory.
- Each reply carries an HTML comment with its conversation ID and reply ID.
- When Cursor sends a reply back, Clyde checks its text and tool calls before restoring provider metadata.
- If a saved record is missing or the reply text changed, Clyde uses the readable message history.
- When Cursor returns only tool calls, Clyde matches the reply by an exact, unique match on those calls.
- When an older reply still contains inline provider metadata in HTML comments, Clyde imports that metadata when Cursor resends the reply.

## Model routing

Clyde rejects routes to disabled providers before publishing a model catalog. After a route matches, Clyde does not retry with another provider. When model resolution fails, Cursor BYOK returns an error under the Cursor error contract. See [adapter model routing](adapter/overview.md) for the shared resolution order.

## Error boundary

Cursor can hide a real provider error message behind a generic rate-limit notice when it receives HTTP 429 or a 5xx status.

Before sending HTTP headers on `cursor_ingress_port`, Clyde guarantees these fields:

- HTTP status is 400 for every error, including upstream failures, local errors, and native Codex forwarding failures.
- `error.type` equals `invalid_request_error`.
- `error.code` uses a specific error code.
- Upstream context-limit and unsupported-model failures keep `context_length_exceeded` and `model_not_supported` so clients can run their own recovery logic. All other upstream failures use a typed `upstream_*` code.

On `port`, a generic OpenAI listener keeps the HTTP status code, error message, and retry guidance from the provider.

Required HTTP status on each listener for example failures:

| Example failure | Generic OpenAI listener (`port`) | Cursor BYOK listener (`cursor_ingress_port`) |
| --- | ---: | ---: |
| Invalid credentials | 401 | 400 |
| Permission denied | 403 | 400 |
| Unknown model | 404 | 400 |
| Rate limit | 429 | 400 |
| Server unavailable | 503 | 400 |
| Anthropic capacity limit | 529 | 400 |

Example Cursor BYOK JSON response when a provider asks the client to wait 30 seconds:

```json
{
  "error": {
    "type": "invalid_request_error",
    "code": "upstream_rate_limited",
    "message": "The provider limits the number of requests. Retry in 30 seconds."
  }
}
```

Cursor also inspects error message text:

- Real failure example: when Anthropic returned `overloaded_error: Overloaded`, Cursor displayed `User Provided API Key Rate Limit Exceeded` even with HTTP 400.
- For an Anthropic capacity error, Clyde states that Anthropic servers are temporarily busy and suggests retrying shortly.
- Streaming capacity failures use that same wording.

After Clyde sends HTTP headers for a stream, it cannot change the HTTP status:

- Clyde ends a failed stream with the error event for that endpoint.
- That error event includes the listener error details.
- A failed stream never reports success or completion.

## Related documentation

Additional documentation for Cursor BYOK and the generic OpenAI listener:

- [OpenAI conformance matrix](adapter/openai-conformance.md)
- [Cursor compatibility warnings](adapter/compatibility.md)
- [Cursor MITM setup](cursor-mitm-setup.md)
- [OpenAI Chat Completions reference](https://developers.openai.com/api/reference/resources/chat)
- [OpenAI Responses create reference](https://developers.openai.com/api/reference/resources/responses/methods/create)
- [OpenAI Models reference](https://developers.openai.com/api/reference/resources/models)
- [OpenAI Completions reference](https://developers.openai.com/api/reference/resources/completions)
- [OpenAI error code guide](https://developers.openai.com/api/docs/guides/error-codes)
