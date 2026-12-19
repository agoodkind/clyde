# OpenAI conformance matrix

This reference records the OpenAI contract for every route the generic OpenAI listener advertises, and the Clyde behavior verified against it. The generic OpenAI listener is the adapter `port`. The Cursor BYOK listener is `cursor_ingress_port`. Clyde selects the contract from the label the accepted connection receives, never from request headers or body.

## Reference snapshot

The contract comes from these sources, read on 2026-09-27. The `access_programs` request field was checked against the Responses create reference on 2026-09-29.

- [Chat Completions reference](https://developers.openai.com/api/reference/resources/chat)
- [Responses create reference](https://developers.openai.com/api/reference/resources/responses/methods/create)
- [Models reference](https://developers.openai.com/api/reference/resources/models)
- [Completions reference](https://developers.openai.com/api/reference/resources/completions)
- [Error code guide](https://developers.openai.com/api/docs/guides/error-codes)
- The `openai` Python SDK 3.19.2 Pydantic models, which mark each required response field
- The official OpenAI Go SDK `github.com/openai/openai-go/v3` v3.88.0, which marks each required response field with an `api:"required"` tag

Clyde checks ordinary responses and streaming events against the fields the Go SDK requires for Codex and Anthropic.

Each table shows how Clyde handles a request or response.

| Result | Meaning |
| --- | --- |
| Implemented | Clyde follows the OpenAI reference. |
| Forwarded | Clyde sends the field to a provider that supports it. |
| Rejected | Clyde rejects the request before contacting the provider. The error identifies the invalid field. |
| Deviation | Clyde differs from the OpenAI reference. |
| Not advertised | Clyde does not offer this method. |

## Errors

| Behavior | Reference | Result |
| --- | --- | --- |
| An upstream 4xx, 500, 502, 503, or 504 returns the upstream status. Another 5xx becomes 500. A failure with no upstream status uses 429 for rate limits, 401 for auth, 502 for network and generic failures, and 503 for an unavailable backend. | Error code guide | Implemented |
| `error.type` follows the status: 400, 404, 405, 409, and 422 are `invalid_request_error`, 401 is `authentication_error`, 403 is `permission_error`, 429 is `rate_limit_error`, 503 is `service_unavailable_error`, and other 5xx are `server_error`. | Error code guide, SDK status classes | Implemented |
| An unknown model returns 404 with code `model_not_found` and param `model`. | Models reference, SDK `NotFoundError` | Implemented |
| A mid-stream Chat failure writes one `data: {"error": ...}` frame with the documented type, then one `[DONE]` frame. | Chat Completions streaming | Implemented |
| `error.message` repeats the upstream diagnostic. The `error` object also includes the `clyde` diagnostics member. | Error code guide | Implemented |

Clyde classifies an explicit Codex prompt rejection under its usage policy as `invalid_request_error` with code `upstream_policy_rejected`. The error message explains the rejection and includes the Clyde request ID.

## Models

| Behavior | Reference | Result |
| --- | --- | --- |
| `GET /v1/models` returns `object: "list"` and model entries with `id`, `object`, `created`, and `owned_by`. `created` is the Unix time when Clyde loaded the catalog. | Models list | Implemented |
| `GET /v1/models/{model}` returns an advertised model or a model a route rule resolves for the surface. | Models retrieve | Implemented |
| For a fallback-only model, Clyde sends `GET /models/{model}` to the OpenAI-compatible upstream. Clyde returns a 2xx model object unchanged and returns 404 `model_not_found` for an upstream 404. | Models retrieve | Forwarded |
| A method other than `GET` returns 405. | Models list | Implemented |
| `DELETE /v1/models/{model}` deletes a fine-tuned model. | Models delete | Not advertised |

## Chat Completions

| Behavior | Reference | Result |
| --- | --- | --- |
| A nonstreaming response always writes `choices[].logprobs`, `message.content`, and `message.refusal`, with JSON null for an absent value. | Chat completion object | Implemented |
| `usage.completion_tokens_details.reasoning_tokens` reports the provider count and is absent when the provider reports none. Codex reports `output_tokens_details.reasoning_tokens`. Anthropic reports `output_tokens_details.thinking_tokens`. | Chat usage object | Implemented |
| `usage.prompt_tokens_details` reports `cached_tokens` and `cache_write_tokens` when the provider reports them. Anthropic reports `cache_read_input_tokens` and `cache_creation_input_tokens`. | Chat usage object | Implemented |
| With `stream_options.include_usage`, every ordinary chunk has `usage: null`, one final chunk has empty `choices` and aggregate usage, and one `[DONE]` ends the stream. | `stream_options.include_usage` | Implemented |
| Without the option, no chunk has a `usage` member and no aggregate chunk is sent. | `stream_options.include_usage` | Implemented |
| `stream_options` without `stream: true` returns 400 with code `invalid_parameter`. | `stream_options` | Rejected |
| A top-level field outside the documented schema and Clyde's extension fields returns 400 with code `unknown_parameter`. | Create request body | Rejected |
| `prompt_cache_key`, `prompt_cache_options`, `safety_identifier`, `prediction`, `user`, and `metadata` are accepted. They do not change generated output. | Create request body | Implemented |
| `verbosity`, `web_search_options`, and `moderation` return 400. No provider path exists. | Create request body | Rejected |
| A field set to its documented default is accepted on every provider. | Create request body | Implemented |

Codex and Anthropic support different request fields. The OpenAI-compatible passthrough provider forwards every field unchanged.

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

| Behavior | Reference | Result |
| --- | --- | --- |
| The Response object repeats `instructions`, `max_output_tokens`, `metadata`, `parallel_tool_calls`, `previous_response_id`, `reasoning`, `store`, `temperature`, `text`, `tool_choice`, `tools`, `top_p`, `truncation`, and `user`, with the documented default for an omitted field. `store` is always false because Clyde stores no responses. | Response object | Implemented |
| `usage.output_tokens_details.reasoning_tokens` and `usage.input_tokens_details` report the Codex and Anthropic counts listed in the Chat rows. | Response usage object | Implemented |
| A provider result missing a required usage detail returns HTTP 502 before a nonstreaming response starts, or `response.failed` after a stream starts. Clyde does not replace an unknown count with zero. | Response usage object, error contract | Implemented |
| The stream starts with `response.created` and `response.in_progress`. The writer completes an open reasoning item before a message or tool item starts, and a reasoning or tool item may start while a message item is open. The stream ends with `response.completed`, `response.incomplete`, or `response.failed`. Every event has `sequence_number`. No `[DONE]` frame is sent. | Responses streaming events | Implemented |
| A reasoning item emits `response.reasoning_summary_part.added` before its text deltas and `response.reasoning_summary_part.done` after `response.reasoning_summary_text.done`. | Responses streaming events | Implemented |
| `response.output_text.delta` and `response.output_text.done` have an empty `logprobs` array. | Responses streaming events | Implemented |
| Each reasoning segment is its own reasoning output item. A reasoning segment after a message or tool item starts a new item with a new id, in the stream and in the nonstreaming object. | Responses streaming events, Response object | Implemented |
| A field the provider omits or overrides returns 400 unless the field is a hint or its value is the documented default. Hints are `prompt_cache_key`, `prompt_cache_options`, `prompt_cache_retention`, `user`, `safety_identifier`, `metadata`, and `stream_options`. | Create request body | Rejected |
| Clyde omits `access_programs` from the Response object and the `response` member of `response.created`, `response.in_progress`, and `response.completed` because neither Codex nor Anthropic reports which access program applied. | OpenAI Go SDK v3.88.0 marks `responses.Response.AccessPrograms` as required. | Deviation |
| `access_programs: null` is accepted. A non-null access program returns 400 with `access_programs` in `error.param` because neither Codex nor Anthropic supports OpenAI access program selection. | Create request body | Rejected |
| A built-in or custom tool the provider cannot run returns 400 for `tools`. | Create request body | Rejected |
| `previous_response_id`, `prompt`, and `conversation` return 400. Clyde stores no responses, prompts, or conversations. | Create request body | Rejected |
| A top-level field outside the documented schema returns 400 with code `unknown_parameter`. | Create request body | Rejected |
| The generic OpenAI listener sends no `X-Clyde-Warning` header and no `clyde.warnings` member. | Create request body | Implemented |
| Retrieve, delete, cancel, input items, compact, and input token methods under `/v1/responses/{id}`. | Responses methods | Not advertised |

Both listeners check the same list of supported fields. Cursor adds [compatibility warnings](compatibility.md). The standard listener checks `access_programs` separately.

## Legacy Completions

| Behavior | Reference | Result |
| --- | --- | --- |
| A nonstreaming request returns `object: "text_completion"`, a `cmpl-` id, choices with `text`, `index`, `logprobs: null`, and `finish_reason`, and usage. | Completion object | Implemented |
| A streaming request returns `text_completion` chunks with incremental `text` and ends with one `[DONE]`. With `stream_options.include_usage`, ordinary chunks have `usage: null` and one final chunk has empty `choices` and usage. | Completions streaming | Implemented |
| `prompt` accepts a string or an array with one string. Token arrays and several prompts return 400. | Create request body | Rejected |
| `suffix`, `echo: true`, `logprobs`, `best_of` above 1, and `n` above 1 return 400. | Create request body | Rejected |
| Forwarded fields follow the Chat Completions provider columns. | Create request body | Implemented |

## Cursor and native Codex implementation gaps

The [Cursor BYOK contract](../cursor.md) requires both listeners to report the same token counts for the same provider response.

Cursor needs compatibility warnings and a final usage chunk for Chat Completions, even when the request omits `include_usage`.

These differences affect what clients see today.

| Request | What Clyde returns today |
| --- | --- |
| Cursor model list | Model entries omit the creation time, `created`. |
| Cursor Chat Completions | Clyde omits reasoning details and cache writes. For Anthropic, it includes prompt details only when the provider reports a cache read. |
| Cursor Responses | When Clyde translates a reply, it reports zero reasoning tokens even if the provider reports seven. It also omits cache writes. |
| Cursor legacy Completions | Clyde uses the Chat Completions format. |
| Local errors | Some Cursor errors keep their original status. For example, an invalid token can produce HTTP 401. |
| Standard OpenAI errors | Clyde converts some upstream server errors to HTTP 500. For example, it changes Anthropic’s capacity error from 529 to 500. |

Clyde forwards a native Codex request when the model resolves to Codex and the request includes valid `X-Codex-Turn-Metadata`. Both listeners preserve the request body, including unknown fields. They also preserve the upstream response bytes and status, even when Cursor requires a different error status. If Clyde itself fails during native forwarding, it uses compatibility error handling on both listeners.

## Out of scope

Files, Audio, Images, Embeddings, Moderations, Batches, Fine-tuning, Assistants, Threads, Vector stores, Realtime, and stored Chat Completions methods are OpenAI products the adapter does not advertise.

Usage notice text insertion is outside this matrix by the 2026-09-27 scope decision.
