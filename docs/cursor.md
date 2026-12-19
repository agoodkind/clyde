# Cursor

Cursor permits users to supply their own publicly accessible OpenAI compatible end point.
We can use this to route requests through native agent CLIs without needing to use a separate API key. 

## Background

Cursor reaches Clyde over two surfaces at the same time: 

- Clyde MITM: A transparent proxy that serves primarily to capture and inspect all network activity for agents. Cursor can be patched to have its proxy settings point at it (see: https://github.com/agoodkind/desktop-via-clyde)
- Clyde OpenAI-compatible ingress: Clyde’s system for translating OpenAI chat completion requests to and from the format expected by upstream subscription-based backends (currently: Codex and Anthropic)

## Cursor BYOK (bring your own key)
Cursor's BYOK speaks the OpenAI Chat Completions schema so we can make cursor actually route chat requests through Clyde ingress.

Cursor uses Clyde’s dedicated BYOK listener. For setup, [select the listener](adapter/overview.md#select-the-listener) and verify its response header. Both listeners use the same OpenAI model catalog and response fields. Cursor adds chat identity, replay metadata, compatibility warnings, tool handling, and thinking display.

For compatibility across Cursor versions, the Cursor listener accepts `reasoning`
as a string such as `"high"` or an object such as `{"effort":"high"}`.

Cursor's own servers call this endpoint across the internet rather than the app reaching it directly, so it has to be publicly reachable through a tunnel, and a localhost or LAN address cannot work. 

This limitation can be worked around by using a Cloudflare tunnel to quickly stand up a public facing endpoint that dumps onto your local host.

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

Semantic validation rejects a route for a disabled provider before publishing
the catalog. A published route match is final and does not fall through to
another provider. A request also returns a model error when no exact entry,
route, or configured fallback resolves it. The OpenAI-compatible error boundary
renders these failures as an HTTP 400 `invalid_request_error` body.

[Adapter model routing](adapter/overview.md) describes the shared resolution
order and catalog validation rules.

## Combined request lifecycle

When you send a message, Cursor routes it out through its proxy setting to the local MITM proxy, on to Cursor’s own backend, through Cloudflare, and then into Clyde’s public ingress.

A single chat turn travels through **both** surfaces in this sequence:

```mermaid
flowchart LR
  app["Cursor app"] --> mitm["Clyde MITM proxy (localhost)"]
  mitm --> servers["Cursor servers"]
  servers --> cf["Cloudflare"]
  cf --> ingress["Clyde OpenAI ingress (public HTTPS)"]
  ingress --> provider["Model provider"]
  provider --> ingress
  ingress --> cf
  cf --> servers
  servers --> mitm
  mitm --> app
```


To recap:
- Cursor MITM: passes through MITM directly via localhost
- Cursor BYOK: routed through Cursor’s servers which then in turn calls our Cloudflare tunnel which then finally passes it down to localhost 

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

## Error Boundary

Clyde returns HTTP 400 with `invalid_request_error` for every error on the Cursor BYOK listener before the response starts. This includes local authentication and validation errors. Upstream failures include a typed `upstream_*` code. After streaming starts, Clyde reports the failure in the terminal stream event. The standard listener preserves the original upstream status and message.

Cursor shows a full BYOK error message when the status is a 4xx. 

On a 5xx or 429 it replaces that message with its own generic notice that lacks any details. This is particularly frustrating when debugging issues that result in a 5xx since they appear as “rate limited” when they really aren’t. 

Cursor displays the diagnostic in the error body when Clyde applies the compatibility rule.

An Anthropic rate limit, for instance, comes back as a 400 that reads "rate limit reached on the Anthropic OAuth bucket; try again shortly".

If you feel like this sounds counterintuitive then you aren’t alone. It’s a half baked design on Cursor’s part, so always returning 4xx allows users to debug robustly without guessing.

HTTP 400 alone is not sufficient. Cursor’s backend also classifies the error body text: it sorts BYOK provider failures into a verbatim passthrough bucket (its `PROVIDER_ERROR`, rendered in the chat as “Provider returned error: {our full JSON}”) and a canned “User Provided API Key Rate Limit Exceeded” bucket that erases `error.message` entirely. During the 2026-07-01 Anthropic Opus incident, a compliant 400 whose message read “anthropic error: overloaded_error: Overloaded” landed in the canned bucket, while past messages containing the bare word “overload” passed through verbatim. The ingress therefore words Anthropic capacity sheds (HTTP 529 or an SSE `overloaded_error` frame) without the upstream tokens; `anthropicOverloadedClientMessage` in `internal/adapter/anthropic_provider_dispatch.go` and its test hold the enforced wording.

- Cursor MITM specifics is covered in [Cursor BYOK MITM setup](cursor-mitm-setup.md)
- Cursor MITM PoC patching (along with other electron desktop clients) can be found at: https://github.com/agoodkind/desktop-via-clyde
