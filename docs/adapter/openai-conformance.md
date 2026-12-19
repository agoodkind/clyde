# OpenAI conformance matrix

Clyde runs two separate listeners that share one OpenAI implementation:

- Generic OpenAI listener (`port`, default `11434`) serves OpenAI-compatible clients such as Codex and routes requests to Codex, Claude, Gemini, or other configured providers. Native Anthropic routes (`/v1/messages` and `/v1/messages/count_tokens`) share `port` with a separate Anthropic envelope.
- Cursor BYOK listener (`cursor_ingress_port`, default `11435`) serves Cursor's bring-your-own-key feature.

Clyde selects client-specific rules from which local port accepted a connection. Request headers, model names, and request bodies do not change that choice. See [listener selection](overview.md#select-the-listener) for how to check bound addresses and the `X-Clyde-Listener` header.

## Reference snapshot

Public OpenAI SDK definitions establish the shared request, response, and streaming fields for both listeners:

- [Chat Completions reference](https://developers.openai.com/api/reference/resources/chat)
- [Responses create reference](https://developers.openai.com/api/reference/resources/responses/methods/create)
- [Models reference](https://developers.openai.com/api/reference/resources/models)
- [Completions reference](https://developers.openai.com/api/reference/resources/completions)
- [Error code guide](https://developers.openai.com/api/docs/guides/error-codes)
- `openai` Python SDK `3.19.2` Pydantic models, which mark each required response field
- Official OpenAI Go SDK `github.com/openai/openai-go/v4` `v4.4.0`, which marks required response fields with `api:"required"`

Clyde checks ordinary responses and streaming events against required OpenAI Go SDK fields for Codex, Claude, and Gemini.

## Errors

Upstream HTTP 4xx, 500, 502, 503, and 504 responses keep the upstream status on a generic OpenAI listener. Other upstream 5xx responses return HTTP 500.

Default HTTP status when a failure on a generic OpenAI listener lacks an upstream status:

| Failure | HTTP status |
| --- | ---: |
| Rate limit | 429 |
| Authentication error | 401 |
| Network or generic failure | 502 |
| Unavailable backend | 503 |

Mapping from HTTP status to `error.type` on a generic OpenAI listener:

| HTTP status | `error.type` |
| --- | --- |
| 400, 404, 405, 409, 422 | `invalid_request_error` |
| 401 | `authentication_error` |
| 403 | `permission_error` |
| 429 | `rate_limit_error` |
| 503 | `service_unavailable_error` |
| Other 5xx | `server_error` |

Other error behaviors on a generic OpenAI listener:

- An invalid bearer token returns HTTP 401 on a generic OpenAI listener. Cursor BYOK listener converts that error to HTTP 400.
- An unknown model returns HTTP 404 with code `model_not_found` and param `model`.
- A mid-stream Chat Completions failure writes one `data: {"error": ...}` frame with the documented `error.type`, followed by one `[DONE]` frame.
- `error.message` repeats the upstream diagnostic.
- The `error` object includes a `clyde` diagnostics member with the request ID and listener.
- An explicit Codex prompt rejection under its usage policy returns `invalid_request_error` with code `upstream_policy_rejected`, a plain explanation, and the Clyde request ID.

## Models

Supported model discovery behaviors:

- `GET /v1/models` returns `object: "list"` and model entries with `id`, `object`, `created`, and `owned_by`.
- `created` reports the Unix time when Clyde loaded the catalog.
- `GET /v1/models/{model}` returns an advertised model or a model that a route rule resolves for that listener.
- For a fallback-only model, Clyde sends `GET /models/{model}` to the OpenAI-compatible upstream, returns a 2xx model object unchanged, and returns HTTP 404 `model_not_found` for an upstream 404.
- HTTP methods other than `GET` return HTTP 405.
- Clyde does not advertise `DELETE /v1/models/{model}`.

## Chat Completions

Chat Completions response and validation behaviors:

- A nonstreaming response always writes `choices[].logprobs`, `message.content`, and `message.refusal`, using JSON `null` for an absent value.
- `usage.completion_tokens_details.reasoning_tokens` reports the provider count when available. Codex reports `output_tokens_details.reasoning_tokens`. Anthropic reports `output_tokens_details.thinking_tokens`.
- `usage.prompt_tokens_details` reports `cached_tokens` and `cache_write_tokens` when available. Anthropic reports `cache_read_input_tokens` and `cache_creation_input_tokens`.
- With `stream_options.include_usage`, every ordinary chunk sets `usage: null`, one final chunk includes empty `choices` and aggregate usage, and one `[DONE]` frame ends the stream.
- Without `stream_options.include_usage` on a generic OpenAI listener, chunks do not include `usage` or an aggregate usage chunk.
- `stream_options` without `stream: true` returns HTTP 400 with code `invalid_parameter`.
- A top-level field outside the documented schema and Clyde extension fields returns HTTP 400 with code `unknown_parameter`.
- `prompt_cache_key`, `prompt_cache_options`, `safety_identifier`, `prediction`, `user`, and `metadata` are accepted and do not change generated output.
- `verbosity`, `web_search_options`, and `moderation` return HTTP 400 before contacting a provider.
- Every field set to its documented default is accepted on every provider.

Per-provider handling for Chat Completions request fields that differ between Codex and Anthropic (OpenAI-compatible passthrough forwards every field unchanged):

| Field | Codex | Anthropic |
| --- | --- | --- |
| `n` greater than 1 | Rejected | Rejected |
| `temperature` | Rejected unless 1 | Forwarded up to 1, rejected above 1 |
| `top_p` | Rejected unless 1 | Forwarded |
| `max_tokens`, `max_completion_tokens`, `max_output_tokens` | Rejected | Forwarded |
| `stop` | Rejected | Forwarded |
| `presence_penalty`, `frequency_penalty` | Rejected unless 0 | Rejected unless 0 |
| `logit_bias`, `seed`, `audio` | Rejected | Rejected |
| `logprobs: true`, `top_logprobs` above 0 | Rejected | Rejected |
| `modalities` other than `["text"]` | Rejected | Rejected |
| `store: true` | Rejected | Rejected |
| `service_tier` | Forwarded | Rejected unless `auto` or `default` |
| `tool_choice` | Rejected unless `auto` | Forwarded |
| `function_call` | Rejected unless `auto` | Rejected unless `auto` |
| `response_format` | `json_object` and `json_schema` use Responses `text.format`; `text` uses the default format. | Forwarded |

## Responses

Responses endpoint behaviors:

- The Response object echoes `instructions`, `max_output_tokens`, `metadata`, `parallel_tool_calls`, `previous_response_id`, `reasoning`, `store`, `temperature`, `text`, `tool_choice`, `tools`, `top_p`, `truncation`, and `user`, using the documented default for an omitted field.
- `store` is always `false` because Clyde does not store responses.
- `usage.output_tokens_details.reasoning_tokens` and `usage.input_tokens_details` report the Codex and Anthropic counts listed under Chat Completions.
- A provider result missing a required usage detail on a generic OpenAI listener returns HTTP 502 before a nonstreaming response starts, or `response.failed` after a stream starts. Clyde does not replace an unknown count with zero.
- A Responses stream starts with `response.created` and `response.in_progress`. It closes an open reasoning item before a message or tool item starts, and allows a reasoning or tool item while a message item is open.
- A Responses stream ends with `response.completed`, `response.incomplete`, or `response.failed`. Every event includes `sequence_number`. Clyde does not send a `[DONE]` frame.
- A reasoning item emits `response.reasoning_summary_part.added` before its text deltas and `response.reasoning_summary_part.done` after `response.reasoning_summary_text.done`.
- `response.output_text.delta` and `response.output_text.done` include an empty `logprobs` array.
- Each reasoning segment uses its own reasoning output item with its own ID in both streaming and nonstreaming responses.
- A field a provider omits or overrides returns HTTP 400 unless it is a hint (`prompt_cache_key`, `prompt_cache_options`, `prompt_cache_retention`, `user`, `safety_identifier`, `metadata`, `stream_options`) or matches its documented default.
- Both listeners include `access_programs` in translated response objects and lifecycle events, returning `null` when a provider does not report an effective access program.
- A non-null `access_programs` request value returns HTTP 400 with `access_programs` in `error.param` because neither Codex nor Anthropic supports OpenAI access program selection.
- A built-in or custom tool that a provider cannot run returns HTTP 400 for `tools`.
- `previous_response_id`, `prompt`, and `conversation` return HTTP 400 because Clyde does not store responses, prompts, or conversations.
- A top-level field outside the documented schema returns HTTP 400 with code `unknown_parameter`.
- Generic OpenAI listener does not send an `X-Clyde-Warning` header or a `clyde.warnings` member.
- Both listeners check the same catalog of supported fields. Cursor BYOK listener adds [compatibility warnings](compatibility.md). Generic OpenAI listener checks `access_programs` separately.
- Clyde does not advertise retrieve, delete, cancel, input items, compact, or input token methods under `/v1/responses/{id}`.

## Legacy Completions

Legacy Completions behaviors:

- A nonstreaming request returns `object: "text_completion"`, a `cmpl-` ID, choices with `text`, `index`, `logprobs: null`, and `finish_reason`, plus `usage`.
- A streaming request returns `text_completion` chunks with incremental `text` and ends with one `[DONE]` frame.
- With `stream_options.include_usage`, ordinary streaming chunks set `usage: null` and one final chunk includes empty `choices` and aggregate `usage`.
- `prompt` accepts a string or an array with one string. Token arrays and multiple prompts return HTTP 400.
- `suffix`, `echo: true`, `logprobs`, `best_of` above 1, and `n` above 1 return HTTP 400.
- Forwarded fields follow the Chat Completions provider table.

## Cursor BYOK and native Codex contracts

Cursor BYOK listener follows [Cursor BYOK contract](../cursor.md):

- Both listeners return the same model timestamps, reasoning items, request echoes, and token counts for the same translated provider response.
- A reported zero differs from an unavailable count. Cursor BYOK listener accepts partial usage and omits unavailable details. Generic OpenAI listener rejects missing required Responses usage details.
- Cursor BYOK listener accepts string reasoning levels, displays synthetic thinking, and emits compatibility warnings for omitted fields and tools.
- Cursor BYOK listener sends usage on both the Chat Completions finish chunk and the final usage chunk even when a request omits `include_usage`. Both chunks report the same totals and count once.
- Both listeners render legacy Completions as `text_completion`.
- Cursor BYOK listener returns HTTP 400 with `invalid_request_error` for every error before HTTP headers, including local errors, upstream failures, and native Codex forwarding failures.
- Generic OpenAI listener keeps upstream HTTP status codes and error messages.

Both listeners forward a Responses request natively when a model resolves to Codex and the request includes a valid `X-Codex-Turn-Metadata` header:

- Both listeners preserve the request body, including unknown fields.
- Both listeners preserve successful upstream response bytes.
- For OpenAI-compatible passthrough, both listeners preserve namespaced function tools and prompt cache keys.
- Generic OpenAI listener preserves upstream error status and body for native Codex requests.
- Cursor BYOK listener applies its HTTP 400 error rule to native Codex failures before HTTP headers.

## Out of scope

OpenAI products Clyde does not advertise:

- Files, Audio, Images, Embeddings, Moderations, Batches, Fine-tuning, Assistants, Threads, Vector stores, Realtime, and stored Chat Completions methods.
- Usage notice text insertion (outside this matrix by the 2026-09-27 scope decision).
