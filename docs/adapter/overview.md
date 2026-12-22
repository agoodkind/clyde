# Adapter Model Routing

Clyde routes adapter requests through one declarative model catalog. Exact
entries describe known capabilities, while ordered routes claim future model
IDs without advertising speculative details.

## Select a listener

Clyde runs two separate local HTTP listeners that accept OpenAI-format API requests. Run `clyde status` to print each listener's bound address from Clyde's running daemon.

Listener ports, `clyde status` fields, and example base URLs:

| Client | Config setting | Status field | Example base URL |
| --- | --- | --- | --- |
| Codex and other OpenAI-compatible clients | `adapter.port` | `adapter.openai.address` | `http://localhost:11434/v1` |
| Cursor BYOK (bring your own key) | `adapter.cursor_ingress_port` | `adapter.cursor.address` | `http://localhost:11435/v1` |

Each listener applies its own contract based only on which local port accepted a connection:

- Cursor BYOK sends requests through its public HTTPS tunnel to `adapter.cursor_ingress_port` because Cursor requires client-specific behavior and hides real error messages on HTTP 429 or 5xx responses.
- Codex and other OpenAI-compatible clients use a generic OpenAI listener on `adapter.port`, even when both clients request the same Codex, Claude, or Gemini model.
- Native Anthropic routes (`/v1/messages` and `/v1/messages/count_tokens`) share `adapter.port` with a separate Anthropic envelope.
- Clyde adds `X-Clyde-Listener: openai` or `X-Clyde-Listener: cursor` to every response so callers can confirm which listener handled a request before comparing usage counts or error statuses.
- Clyde writes that listener label to request logs and includes `X-Clyde-Listener` inside captured responses.

## Authenticate adapter requests

`adapter.require_token` supplies a literal inbound bearer token.
`adapter.require_token_env` reads a named environment variable, and
`adapter.require_token_file` reads a credential file. Configure at most one
source. Omit unused reference settings; explicit empty references fail
validation. A nonempty `CLYDE_ADAPTER_TOKEN` overrides the configured
token after Clyde validates its source.

Both `adapter.openai_compat_passthrough` and entries under
`adapter.passthrough_overrides` accept `api_key_file` alongside the existing
`api_key` and `api_key_env` settings. A file source cannot accompany either
other source. A literal `api_key` retains precedence over `api_key_env`.

Clyde resolves relative credential paths against the directory containing
`config.toml` and trims surrounding whitespace, including trailing newlines,
from file and environment credentials. Missing, unreadable, and empty
references reject configuration loading. Errors identify the setting without
printing its credential.

The adapter reads its inbound token during startup. Changing that credential
requires a daemon reload. The configuration watcher watches `config.toml`,
not credential files. Passthrough requests read their configured environment
or file credential for each request. A read failure rejects that request
before Clyde contacts the upstream. Invalid configuration reloads preserve
the running adapter and its inbound token.

## Read Claude account limits

Configure one Anthropic login per dedicated listener to read the
[account usage endpoint](openai-conformance.md#account-usage). Each request
uses the login for that listener. A quota lookup never switches logins.

Clyde reports the five-hour and weekly allowances that Claude shares
across models. For example, if Claude reports 69% weekly usage and an
exhausted model allowance, the account has 31% of its weekly allowance
left. If Claude omits the five-hour window, Clyde returns `null` for
`primary`. Clyde caches each login's readings for up to one minute or
until the first reset, whichever comes first.

## Resolve a model

The [Antigravity backend](antigravity.md) serves Gemini models through the
OpenAI-compatible adapter.

Clyde resolves one model request across the Cursor, generic OpenAI-compatible,
and native Anthropic ingress surfaces. Each route rule names the surfaces where
its claim applies.

For a nonempty model ID, resolution follows this order:

1. Resolve an exact model declaration or alias.
2. Select the first matching route rule for the ingress surface.
3. Use the configured OpenAI-compatible fallback.
4. Return a model error.

The `default_model` applies only when the caller omits the model. It never
replaces an unknown nonempty model ID.

A published route match is final. Clyde does not continue to a later route or
the fallback. Semantic validation rejects route configuration for a disabled
provider before publishing the catalog. Native Anthropic requests must also
resolve to the Anthropic provider.

## Advertise known models

The `/v1/models` response contains advertised exact catalog IDs and aliases for
enabled providers. Wildcard matches route immediately but never appear in that
response.

When the Anthropic provider is enabled, the daemon also asks the Anthropic
Models API which models the Claude account offers. It asks once at startup and
then every 30 minutes. If a request fails, Clyde keeps the last list it
received. For each account model `M`, `/v1/models` lists these names:

| Name | When Clyde lists it | Effort | Model sent to Anthropic |
|---|---|---|---|
| `M` | Always | `medium` by default when `M` supports it | `M` |
| `M[1m]` | `M` accepts at least 1,000,000 input tokens | `medium` by default when `M` supports it | `M` |
| `M-<effort>` | Once for each effort that `M` supports | Fixed to `<effort>` | `M` |

Each of these names resolves with the context window, output limit, efforts,
vision support, and adaptive thinking that Anthropic reports for `M`. A request
for `M-<effort>` that sets a different effort fails with an invalid request
error. When the configuration already declares one of these names, Clyde
resolves the name from the configuration and still lists it.

An exact model entry defines a capability profile covering context window size, output token limit, reasoning levels, tool support, vision support, and thinking support. Reasoning effort values behave as follows:

- Passing `none` explicitly requests disabled reasoning.
- Omitting reasoning effort lets a model alias or target model supply its default effort.
- On OpenAI-compatible passthrough routes, an upstream provider validates standard reasoning levels even when a local model profile lists only a subset.
- A fixed-effort alias rejects a request that specifies a conflicting reasoning effort. This strict rejection is Clyde-specific behavior. For example, if `clyde-fable-5-high-thinking` is pinned to `high` and a request sends `"reasoning_effort": "low"`, Clyde rejects that request. If the request omits `"reasoning_effort"` or sends `"high"`, Clyde accepts it and uses `"high"`.
The profile may map a public reasoning effort to a provider wire value without
changing the caller-facing capability name.
Transport-specific context limits report the same transport Clyde uses for the
request.

A wildcard match preserves the requested wire model and caller-provided
controls. Its tools, vision, context, and output capabilities remain unknown,
so Clyde does not reject the request using invented defaults.

## Configure the catalog

TOML loading is permissive. Clyde ignores keys it does not recognize, including
misspelled, retired, unsupported, and legacy model-routing keys. A misspelled
required field still leaves its recognized catalog entry incomplete, so
semantic validation rejects that entry.

Malformed TOML still prevents loading. Permissive decoding applies to keys, not
to invalid TOML syntax.

Recognized catalog entries still receive semantic validation. Clyde rejects
invalid references, limits, aliases, defaults, provider claims, and route
patterns before publishing a registry. Ignored legacy keys cannot restore
legacy routing because only the declarative catalog feeds the registry.

Model declarations own their pricing. Changes to models, profiles, routes,
aliases, and model-local pricing hot-apply as one catalog. Clyde keeps the
current registry when a replacement catalog fails validation.

Use [the example configuration](../../clyde.example.toml) for the current TOML
shape. The following tests enforce the catalog contract without duplicating it
here:

- [Configuration loading and validation](../../internal/config/model_catalog_test.go)
- [Registry resolution and advertisement](../../internal/adapter/model/catalog_registry_test.go)
- [Codex provider request shaping](../../internal/adapter/codex/request_builder_test.go)
- [Anthropic provider request shaping](../../internal/adapter/anthropic/backend/request_builder_test.go)
- [End-to-end routing through fake providers](../../internal/adapter/model_routing_end_to_end_test.go)
- [Transport-specific capability reporting](../../internal/adapter/codex/capabilities_test.go)
- [Transport-aware model listing](../../internal/adapter/server_models_test.go)
- [Hot-apply change classification](../../internal/config/change_class_test.go)
- [Atomic catalog hot apply](../../internal/adapter/apply_config_test.go)
- [Model-local pricing hot apply](../../internal/daemon/config_apply_pricing_test.go)

## Serve the Responses API

The adapter serves the OpenAI Responses API at `POST /v1/responses` on the same
OpenAI-compatible route family and bearer auth as `/v1/chat/completions`.
Generic requests use a typed projection into the shared chat pipeline. They run
the same resolver, preflight, and provider dispatch as chat requests. The
Cursor listener adds compatibility warnings, and the generic OpenAI listener
rejects the same fields before dispatch.

An authenticated native Codex request takes a narrower path. It must carry
valid `X-Codex-Turn-Metadata`, and its top-level model must resolve to Codex.
Clyde then forwards the native Responses body and unknown fields without typed
projection. It replaces inbound credentials with the configured Codex OAuth
token and account identity, strips hop-by-hop headers, and refreshes OAuth once
after an upstream 401 or 403. Requests outside that exact match keep using the
generic projection path.

A non-streaming request returns a Responses response object. A streaming request
returns the Responses SSE event sequence with named lifecycle events, from
`response.created` and `response.in_progress` through `response.completed` or
`response.failed`, and it never emits `data: [DONE]`. One `resp_` id stays stable
across the stream and the terminal object. The
[`handleResponses`](../../internal/adapter/server_responses.go) handler and the
[streaming writer tests](../../internal/adapter/responses_writer_test.go) hold
the behavior, and the [event names](../../internal/adapter/openai/responses_events.go)
list the full lifecycle set.

The adapter also reports which request fields and tool types the resolved
provider cannot honor. See [adapter compatibility warnings](compatibility.md)
for the Cursor warning contract, the per-provider field dispositions, and the
unsupported-tool behavior. The [OpenAI conformance matrix](openai-conformance.md)
records the generic OpenAI listener contract for every advertised route.

When `capture_ingress` is enabled, the daemon opens the shared capture database
even if MITM listeners are disabled. A native request records the ingress
request, transformed upstream request, raw upstream response, and client
response. Capture copies remove adapter and OAuth tokens, account identifiers,
and cookies. Forwarded bytes remain unchanged.
