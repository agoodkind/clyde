# OpenAI API conformance

Clyde conforms to the official OpenAI API specification across both local HTTP listeners:

- Generic OpenAI listener (`port`, default `11434`) serves OpenAI-compatible clients such as Codex and routes requests to Codex, Claude, Gemini, or other configured providers. Native Anthropic routes (`/v1/messages` and `/v1/messages/count_tokens`) share `port` with a separate Anthropic envelope.
- Cursor BYOK listener (`cursor_ingress_port`, default `11435`) serves Cursor's bring-your-own-key feature.

Clyde selects client-specific rules based only on which local port accepted the connection. Request headers, model names, and request bodies do not change that choice. See [listener selection](overview.md#select-a-listener) for bound addresses and the `X-Clyde-Listener` header.

This document lists only where Clyde adds behavior, rejects unsupported OpenAI features, differs by provider, or differs between the two listeners. Everything else follows the official OpenAI references below:

- [Chat Completions reference](https://developers.openai.com/api/reference/resources/chat)
- [Responses create reference](https://developers.openai.com/api/reference/resources/responses/methods/create)
- [Models reference](https://developers.openai.com/api/reference/resources/models)
- [Completions reference](https://developers.openai.com/api/reference/resources/completions)
- [Error code guide](https://developers.openai.com/api/docs/guides/error-codes)
- `openai` Python SDK `3.19.2` and official OpenAI Go SDK `github.com/openai/openai-go/v4` `v4.4.0`

## Supported and unsupported endpoints

When a listener advertises zero models, the standard model list returns `{"object":"list","data":[]}`.

Supported OpenAI routes:

- `POST /v1/files` and `GET /v1/files` accept uploads and list files.
- `GET /v1/files/{id}` and `DELETE /v1/files/{id}` read metadata and delete files.
- `GET /v1/files/{id}/content` downloads the original bytes.
- `GET /v1/models` and `GET /v1/models/{model}` (`created` reports the Unix time when Clyde loaded the catalog; fallback-only models query `GET /models/{model}` upstream; `GET /v1/models?client_version=<version>` returns the Codex CLI catalog object with a `models` array on both listeners)
- `POST /v1/chat/completions`
- `POST /v1/responses`
- `GET /v1/responses/{id}` and `DELETE /v1/responses/{id}` retrieve and delete saved responses.
- `POST /v1/completions` (Legacy Completions: OpenAI's older plain-text `prompt` API returning `choices[].text`)

OpenAI endpoints Clyde does not advertise:

- `DELETE /v1/models/{model}`
- Response cancellation, input item listing, compaction, and input token counting methods
- Audio, Images, Embeddings, Moderations, Batches, Fine-tuning, Assistants, Threads, Vector stores, Realtime, and stored Chat Completions methods

## Shared uploads

All listeners that accept the adapter bearer token share one private file
store. Clyde requires a configured token for these routes. Clients upload
a multipart form with `file` and `purpose` and receive a `file-clyde-` ID.
Clyde accepts files up to 512 MiB. Clyde lists and deletes only its local uploads.

Uploads expire after 30 days unless the client sets `expires_after[anchor]`
to `created_at` and specifies `expires_after[seconds]` between 3,600 and
2,592,000. Clyde removes expired content on the next upload, read, or listing.
Listing supports `purpose`, `limit`, `order` and `after`. If the file in
`after` expires or a client deletes it, Clyde returns an invalid cursor
error. Clients can restart the listing without `after`.

Attach a PDF to a user message with an `input_file` part on Responses or
a `file` part on Chat Completions. Each part accepts a stored file ID or
inline base64 file data with a filename. An `input_image` part also accepts
an image file ID. For example, a Responses client can reference a PDF it
uploaded earlier.

```json
{"type":"input_file","file_id":"file-clyde-62ab15fd-b464-461c-a892-b597d4692920"}
```

Clyde converts UTF-8 text attachments to text and sends images to models
that accept images. Direct Antigravity, Anthropic, and Codex requests
support PDFs. Direct Antigravity also supports audio and video files.
A client can supply WAV or MP3 data in an `input_audio` part.
Clyde rejects unavailable files, unsupported media, and remote file URLs
before generation.

## Saved responses

When the daemon has an adapter bearer token, Clyde saves completed translated
and native Codex Responses for 30 days. Send `store: false` to skip storage.
Use the `resp_clyde_` ID to retrieve or delete the response on any listener
that accepts the adapter bearer token.

Clyde saves input as an ordered array of Responses items and converts a
string input to one user message. Clyde preserves file IDs in the input
items and saves each turn's instructions separately.

Send a saved Clyde ID in `previous_response_id` to continue on a model
that Clyde translates. Clyde reads the prior input, output, and file
references before sending the new request. Clients can send the same
prior ID more than once to start separate branches. Each new request
supplies its own top-level `instructions`.

When the prior response requested tools, send one result per `call_id`.
Results can arrive in any order. Clyde rejects unknown or duplicate IDs
before generation. A different provider receives the calls and results
without the original provider's private reasoning or tool signatures.
Codex can reuse its own encrypted reasoning when the configured replay
policy permits it. Gemini checks the conversation and the original calls
before reusing its tool signatures.

Translated Responses include the local ID in the response object. Native
Codex Responses report the local ID in the `X-Clyde-Response-ID` header and
keep the upstream ID in the original response body. For an uncompressed
stream, Clyde saves the response before forwarding the completed event.
Clyde buffers compressed streams and JSON responses for storage. Clyde
forwards the response as usual and skips storage when a response object,
compressed body, or decoded body exceeds 8 MiB.

Codex requires `store: false` for requests that use ChatGPT credentials.
When local storage is enabled, Clyde converts an explicit `store: true` to
`store: false` before forwarding the native request to Codex.

## Account usage

Clyde supports `GET /v1/usage/me` as an extension for clients that read
the [Codex account rate limits](https://developers.openai.com/codex/app-server/).
The request requires the adapter bearer token and a listener that exposes
exactly one enabled provider with usage support. Clyde rejects ambiguous
requests before querying a provider.

The response uses the result of `account/rateLimits/read`. For example, an
account with 97% of its five-hour allowance and 5% of its weekly allowance
remaining returns the following measurements.

```json
{
  "rateLimits": {
    "primary": { "usedPercent": 3, "windowDurationMins": 300, "resetsAt": 1797929657 },
    "secondary": { "usedPercent": 95, "windowDurationMins": 10080, "resetsAt": 1798175115 }
  }
}
```

`resetsAt` uses Unix seconds. A missing reset time or window appears as
`null`. Clyde returns an error if the provider omits both windows or
reports invalid or expired measurements.

## Clyde-specific behavior

Behaviors that extend or narrow the standard OpenAI contract on a generic OpenAI listener:

| Area | Behavior |
| --- | --- |
| Error diagnostics | Limits error diagnostics to the request ID, listener, log hint, available provider and model routing details, and compatibility warnings. The `x-request-id` response header identifies the same request. |
| Request body limit | Chat Completions and Responses default to 32 MiB per request. A positive `adapter.max_chat_request_body_bytes` caps total bytes across all chunks, and Responses checks the decompressed size. Both listeners return HTTP 400 with `invalid_request_error` and the byte limit for oversized bodies. |
| Unlimited body size | Setting `adapter.max_chat_request_body_bytes` to `0` disables request size checks while keeping model context limits. Large requests can still exhaust memory even with incremental decoding. |
| Codex policy rejections | Returns `invalid_request_error` with `code: "upstream_policy_rejected"`, a plain explanation, and the Clyde request ID. |
| Context-limit rejections | Provider rejections from Codex, Anthropic, and Gemini return HTTP 400 with `error.code` set to `context_length_exceeded`, `error.param` set to `messages`, and the provider message. |
| Unsupported model rejections | Provider rejections from Codex, Anthropic, and Gemini return `error.code` set to `model_not_supported` and `error.param` set to `model`. |
| Quota exhaustion | On `/v1/responses`, returns HTTP 429 with `error.code` set to `insufficient_quota` and `error.type` set to `usage_limit_reached`, plus `error.resets_at` in Unix seconds when available so Codex stops retrying. On `/v1/chat/completions`, keeps HTTP 429 with `rate_limit_error` and omits `resets_at`. |
| Unmapped upstream failures | Failures without an upstream HTTP status map to HTTP 429 (rate limit), 401 (authentication), 502 (network or generic failure), or 503 (unavailable backend). Upstream 5xx statuses other than 500, 502, 503, and 504 return HTTP 500. |
| Conversation history | Clyde accepts `previous_response_id` for [saved Clyde responses](#saved-responses). Requests with `prompt` or `conversation` return HTTP 400. |
| Gemini tool signatures | Clyde saves tool signatures locally and groups parallel calls from one response. Streaming and non-streaming Responses clients return the original `function_call` items with their `function_call_output` items without added signatures or replay markers. |
| Parallel Gemini searches | When Gemini requests a web search alongside a client tool, Clyde runs the search and saves its result with the signed call in the local reply store. When the client returns the tool result, Clyde sends Gemini both calls in their original order and both results. |
| Gemini reasoning | When a client requests `reasoning.encrypted_content`, Clyde includes the available signature in both the completed reasoning item and the final response. Clyde streams visible text while it waits for the signature. |
| Codex subagents on Gemini | When the Antigravity profile includes conversation labels, Clyde identifies each subagent, its immediate parent and the original conversation. Clyde presents a standalone report as an internal message when its sender matches an earlier `spawn_agent` result in the request. Unmatched text remains user input. Clyde links the report to its source step only when the conversation and reply match one recorded generation. |
| Gemini rate limits | Before sending output, Clyde retries a generic HTTP 429 response up to twice with increasing delays. Google can specify the wait time. Clyde gives another available account priority and does not retry an explicit quota exhaustion error on the affected account. |
| Incomplete Gemini generation | Retries empty or usage-only streams within the provider retry budget. If the retry budget runs out, the generic OpenAI listener returns HTTP 502 and the Cursor listener returns HTTP 400. If Clyde has already sent part of the answer, it ends the stream with the endpoint's error event. |
| Tool output images | Normalizes `function_call_output` and `custom_tool_call_output` with the regular message converter. Forwards valid images as image blocks for vision-enabled Antigravity and Anthropic models, or logs a warning and inserts `[image]` text when vision is disabled or the image URL uses an unsupported format. |
| `access_programs` | Always returns `null` in Responses output and rejects non-null inputs with HTTP 400. |
| Missing Responses usage | On a generic OpenAI listener, returns HTTP 502 (non-streaming) or `response.failed` (streaming) instead of substituting zero. |
| Optional no-op hints | Accepts `prompt_cache_key`, `prompt_cache_options`, `prompt_cache_retention`, `safety_identifier`, `prediction`, `user`, `metadata`, `client_metadata`, and `request_country` without changing output. |
| Usage notices | Usage notice text insertion is outside this contract. |

## Responses input history

Clyde marks plaintext collaboration calls with an empty `encrypted_function_args` array. Codex then sends the assignment as readable text. When Clyde translates an `agent_message`, it preserves the sender, recipient, and text in conversation order. Both listeners reject unreadable assignments before calling the provider.

For Gemini, Clyde formats these deliveries as high-priority internal messages. It includes the UTC timestamp only when Codex supplies one. Other providers receive attributed user messages.

Clyde records the parent call before Codex can start the child. It uses the child request to associate the task path with a conversation in the current account, project, and root conversation. Gemini receives a source reference only when the delivery matches one recorded call or reply. Clyde preserves failure notices even when the child did not produce a reply.

For Gemini, Clyde restores completed web searches from the private reply store as tool calls and results. If Clyde cannot match a search to its original conversation and provider, it logs the omission. It does not send Gemini a substitute assistant message or run the old search again.

Clyde adds tool definitions to the catalog separately from conversation messages. Providers retain their existing rules for private reasoning and compaction checkpoints.

When Clyde cannot translate an input item or content part, the OpenAI listener returns HTTP 400 and identifies its position. Cursor reports a compatibility warning and keeps supported content. Both listeners require usable input. Native forwarding preserves the original items.

## Streaming Responses input

Clyde reads the input array one item at a time when the first field specifies
an Antigravity model within the first 512 decoded bytes. An explicit backend
override, a later model field, or a provider that needs the original bytes
selects the buffered reader. Both readers validate the request before sending
it to the provider. Clyde retains the converted conversation and reuses the
encoded Code Assist request for retries.

When ingress capture and recording are active, Clyde keeps a copy of the
decoded upload in memory until the end of the exchange. It moves an upload
above 16 MiB to a private temporary file. Clyde removes the directory entry
before writing and closes the file after the exchange. With [body redaction](../logging/config.md) enabled, Clyde scans for credentials
even beyond the capture limit. If Clyde cannot safely redact a partial
request, it stores a redaction marker.

Enabling `adapter.debug_raw_responses_capture` saves the original decoded
request bytes up to the capture limit for this streaming path. These bytes
can include credentials and private content. Clyde still strips credential headers. The capture store setting controls
response body redaction. The streaming option defaults to false.

## Rejected fields and provider limits

Fields rejected with HTTP 400 across all translated providers:

- Unrecognized top-level fields (`unknown_parameter`)
- `stream_options` without `stream: true` (`invalid_parameter`)
- `verbosity`, `web_search_options`, and `moderation`
- Built-in or custom tools in Responses that the target provider cannot run (Antigravity supports `web_search` via Google Search grounding directly when no function tools are declared, or via a separated internal search call when function tools are present)
- On Legacy Completions (`/v1/completions`): token-array prompts, multiple prompts, `suffix`, `echo: true`, `logprobs`, `best_of` above 1, and `n` above 1

Request fields that Codex, Anthropic, and Antigravity handle differently (OpenAI-compatible passthrough forwards every field unchanged; when a provider uses `transport = "cli"`, Clyde also enforces the CLI driver's declared capabilities and rejects unsupported sampling, output-cap, stop-sequence, `tool_choice`, and `response_format` values on the generic OpenAI listener):

| Field | Codex | Anthropic | Antigravity |
| --- | --- | --- | --- |
| `parallel_tool_calls: false` | Forwarded | Limits tool use to one call per turn | Enforces at most one tool call per turn |
| `n` above 1 | Rejected | Rejected | Rejected |
| `temperature` | Rejected unless 1 | Forwarded up to 1 | Forwarded |
| `top_p` | Rejected unless 1 | Forwarded | Forwarded |
| `max_tokens` / `max_completion_tokens` / `max_output_tokens` | Rejected | Forwarded | Forwarded |
| `stop` | Rejected | Forwarded | Forwarded |
| `presence_penalty` / `frequency_penalty` | Rejected unless 0 | Rejected unless 0 | Rejected unless 0 |
| `logit_bias` / `seed` / `audio` | Rejected | Rejected | Rejected |
| `logprobs: true` / `top_logprobs` above 0 | Rejected | Rejected | Rejected |
| `modalities` other than `["text"]` | Rejected | Rejected | Rejected |
| `service_tier` | Forwarded | Rejected unless `auto` or `default` | Rejected unless `auto` or `default` |
| `tool_choice` | Rejected unless `auto` | Forwarded | Forwarded |
| `function_call` with `functions` | Accepts `auto` | Translates legacy choices | Translates legacy choices in upstream mode |
| `response_format` | Maps JSON formats to `text.format` | Forwarded | Forwarded |

For legacy Chat requests, Clyde converts function definitions and earlier results to tools. Clyde returns a single `function_call` in messages and streaming deltas. A response with multiple calls cannot use this format.

Both listeners encode control characters in assistant text as JSON escapes.
For example, a client that decodes a terminal color sequence receives the
original escape character.

## Listener differences

How a generic OpenAI listener and a Cursor BYOK listener differ from each other (see [Cursor BYOK contract](../cursor.md) for full Cursor details):

| Area | Generic OpenAI (`port`) | Cursor BYOK (`cursor_ingress_port`) |
| --- | --- | --- |
| Shared fields and token counts | Exact OpenAI fields and counts | Exact OpenAI fields and counts |
| Missing Responses usage | Returns HTTP 502 or `response.failed` | Accepts partial usage and omits unavailable details |
| Chat streaming usage | Requires `stream_options.include_usage` | Always sends finish and final usage chunks |
| Unsupported fields and tools | Rejects with HTTP 400 | Drops or overrides and emits [compatibility warnings](compatibility.md) |
| Errors before HTTP headers | Preserves upstream HTTP status | Always returns HTTP 400 with `invalid_request_error` |

CLI mode uses [local CLI predictions](compatibility.md#local-cli-predictions).
With the default `upstream` transport, both listeners use native forwarding
when the request includes a valid `X-Codex-Turn-Metadata` header and the
model resolves to Codex.

- Both listeners preserve unknown fields and successful response bytes.
- Both listeners keep namespaced function tools and prompt cache keys on OpenAI-compatible passthrough.
- Generic OpenAI listener keeps the upstream error status and body.
- Cursor BYOK listener converts failures before HTTP headers to HTTP 400.
