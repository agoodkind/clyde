# Wire baseline

When Cursor (or any Agent chat interface) sends a chat through Clyde's OpenAI Chat Completions Endpoint, the request has to leave us looking exactly like the real native client the provider expects. If our outbound request does not match their expected shape, they can reject it outright, bill it against the wrong plan, or miss the prompt cache and make every turn slower and more expensive. So Clyde learns what the provider client puts on the wire and replays it.

Clyde learns that wire shape from the genuine article. When you run real `claude` or `codex` through Clyde's MITM proxy (see [Cursor](cursor.md) for how that traffic is routed), the proxy records the request's wire shape for the baseline: the headers, the beta flags, and the body field set. The proxy strips secrets and prompt text before it writes the shape. That recording becomes a per-upstream baseline, one learned identity per model, and it keeps itself current as the real clients change. There is nothing to configure.

A fresh install starts from a built-in seed instead of an empty baseline. [wireseed.go](../internal/providers/claude/mitmcontrib/wireseed.go) records the Claude Code request shapes captured for each model, without billing attestations or tool lists. [wireseed.go](../internal/providers/antigravity/mitmcontrib/wireseed.go) records the initial Antigravity Code Assist request shapes for the `antigravity` upstream. When the daemon opens a capture store that does not contain shapes for a seeded upstream, it writes those seed shapes and builds the first baseline from them. Live captures add to the same shape corpus, and each later baseline includes both the seed shapes and the learned ones.

```mermaid
flowchart LR
  cli["Real claude / codex CLI"] --> mitm["Clyde MITM proxy"]
  mitm --> baseline["Per-upstream baseline, one identity per model"]
  cursor["Cursor chat"] --> adapter["Clyde adapter"]
  baseline --> adapter
  adapter --> provider["Provider backend"]
```



## One identity per model

The catch is that the right wire identity is not the same for every model. The provider sends different flags for different models, and some of those flags depend on your account.

When a Cursor request comes in, we apply the identity learned for that exact model, which means the flags we set on the request is the one the provider client itself would send for that model on your account. Put the wrong model's identity on a request and the backend rejects it, because you have just claimed a capability your account does not hold for that model.

A model Clyde has never seen has no identity to replay, so the request fails with a clear 503 that names the model. Seeding it is not a config edit, it is one ordinary session: run `claude` or `codex` once with that model through the MITM, and within about a minute the baseline has learned it and the model works.

## Headers the adapter replays

The adapter sends the learned user agent, version, and beta flags, plus a fixed list of Claude Code identity headers such as `x-app` and the `x-stainless-*` headers. Headers such as `x-claude-code-request-class` and `x-claude-code-context-compacted` describe one captured request, and the adapter leaves them out. When the baseline contains a constant header outside the list, the daemon logs `anthropic.wire_baseline.headers_not_replayed` with the header name, and the adapter does not send that header until someone adds it to the list.

## Stripping flags on purpose

Faithful replay is the default, but you can name capability flags to drop from the outbound request through the `strip_wire_flags` list in config. It is provider-neutral, so the same list applies to whichever capability header a given provider sends, and an empty list replays the learned identity untouched. The flag names are vendor-specific, so they live in your local config and never in the repo.

## What we cannot fake

If a provider computes a per-request attestation we cannot forge, for example the billing hash claude-code stamps into its first system block, or the attestation header codex sends. Clyde replays the last value it saw, which is honest but can go stale and get rejected on the next turn.

## Drift

A periodic check compares fresh captured traffic against the saved baseline and records when they disagree. It is there to tell you the shape moved, nothing more, because the learner re-learns on its own and the live identity stays current without anyone touching it.

## Seeding by hand

The baseline normally learns itself from live traffic. To rebuild it right away from the shapes already in the capture store, run `clyde mitm baseline seed --upstream claude-code`.



Reference config can be found in the [config example](../clyde.example.toml).