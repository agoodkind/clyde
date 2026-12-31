# Antigravity backend

Antigravity serves configured models on the OpenAI-compatible adapter.
Clyde requires a non-empty wire model name before sending a request.

The `/v1/models` endpoint lists all advertised Antigravity catalog entries
from `[adapter.models.*]` without filtering them through
`fetchAvailableModels`. Wildcard routes can match model IDs that do not
have an advertised catalog entry.

Before streaming begins, Clyde retries retryable upstream HTTP errors up to
two times when the retry delay does not exceed 15 seconds. Clyde uses the
upstream retry delay when present or exponential backoff with jitter
starting at 500 milliseconds. Terminal errors such as `QUOTA_EXHAUSTED`,
`MODEL_CAPACITY_EXHAUSTED`, and daily quota failures return immediately.
On the generic OpenAI listener, Clyde forwards upstream retry delays in
the `Retry-After` HTTP header.

Code Assist can report an error in the body of an HTTP 200 response.
Clyde applies the same error mapping to those errors. If Clyde already
started the client stream, it reports the failure in the stream.

## Group models by reasoning effort

Advertise one model and map each effort to its provider model ID in
`effort_wire_models`.

For example, this Hydrogen profile allows 262,144 output tokens. The model
declaration lowers that limit to 65,536 for extra-high effort only.

```toml
[adapter.models.Hydrogen]
provider = "antigravity"
profile = "gemini-text-262144"
advertise = true
default_effort = "low"
effort_max_output_tokens = { xhigh = 65536 }

[adapter.models.Hydrogen.effort_wire_models]
low = "gemini-4-hydrogen-low"
medium = "gemini-4-hydrogen-medium"
high = "gemini-4-hydrogen-high"
xhigh = "gemini-4-hydrogen-xhigh"
```

Each limit must match a configured effort and fall between 1 and the
profile maximum. The catalog reports one maximum for the model. When a
request selects an effort with a lower limit, Clyde sends that limit to
Code Assist unless the client requests fewer tokens.

## Login and project

Clyde checks its own managed token file before reading provider-owned logins.
The managed file path is `$XDG_STATE_HOME/clyde/antigravity/oauth-token.json`.
When configuration supplies a client ID, Clyde verifies `client_id_sha256` in
that file before using the stored tokens.

If Clyde's managed token file is absent or does not match the configured
client ID, Clyde checks Keychain item `agy-auth` on macOS. If Keychain omits
that item, Clyde checks `credentials_file` or the default Antigravity token
files. Clyde refreshes access tokens in memory and leaves provider-owned
logins unchanged.

| Command | Flags | Behavior |
| --- | --- | --- |
| `clyde auth antigravity login` | `--callback-port` (default `51121`, `0` for ephemeral), `--no-browser` | Opens Google OAuth consent, exchanges the authorization code, verifies Code Assist onboarding, and saves tokens |
| `clyde auth antigravity status` | none | Reports credential source, account email, project ID, and token expiry without printing secret values |
| `clyde auth antigravity logout` | none | Deletes Clyde's managed token file and leaves Keychain and `~/.gemini` files unchanged |

By default, browser sign-in binds `http://localhost:51121/oauth-callback`.
Setting `redirect_uri` under `[adapter.antigravity]` overrides that callback
URL. Passing `--no-browser` prints the consent URL and reads a pasted redirect
URL or authorization code from standard input.

If Google requires account verification, Clyde opens the verification link
and waits for Enter. With `--no-browser`, Clyde prints the link without
opening it. Complete verification in the browser, then press Enter in the
terminal. If the link expires, press Enter to request a new one. Clyde
checks the account again before saving the profile.

Clyde reads one OAuth client ID source and one OAuth client secret source
from `[adapter.antigravity]`.

| Credential | Inline value | Environment variable | File path |
| --- | --- | --- | --- |
| OAuth client ID | `client_id` | `client_id_env` | `client_id_file` |
| OAuth client secret | `client_secret` | `client_secret_env` | `client_secret_file` |

Relative file paths resolve from the directory containing `config.toml`.
When the configuration omits a project, Clyde calls `loadCodeAssist` and
caches its project for the current credential fingerprint. An account
without a project or tier needs an Antigravity sign in before Clyde can
discover its project.

## Account limits

Each [account usage request](openai-conformance.md#account-usage) uses
the Antigravity login for the listener that accepted it. Clyde asks Code
Assist for the project's quota with `retrieveUserQuotaSummary`. The Gemini
model group shares a five-hour limit and a weekly limit. Clyde converts
the remaining fraction for each window to a percentage used and excludes
other model groups.

Concurrent requests for the same login share one lookup. Clyde reuses a
successful result for up to one minute. An earlier quota reset or a change
of credentials requires a fresh reading.

## Requests and tool calls

Code Assist receives the Gemini request inside an envelope that identifies
the model, project, request, and conversation session. Both streaming and
collected replies use the Code Assist stream. Clyde converts the stream
into the response format the calling client requested.

Clyde joins the data lines of each server-sent event before decoding the
response. It ignores comments and stops at a `[DONE]` marker or a
`done` event. Prompt cache pings use the same event reader.

Clyde waits up to 120 seconds for Code Assist to return response headers.
The headers and each subsequent read that returns bytes restart the
120-second timer. An active stream can run longer than 120 seconds.
If the caller cancels the request, Clyde stops reading immediately.

Clyde resolves the Antigravity client version from `/Applications/Antigravity.app`
when that bundle is installed. When the bundle is absent, Clyde uses
`client_version` from `[adapter.antigravity]`. When both are absent, Clyde
queries the Antigravity Hub release manifest and caches the version in memory
with a built-in minimum version floor.

When a Responses client returns a Gemini thought signature in a reasoning
item immediately before a plain assistant reply, Clyde puts the signature
on the reply text. If the item includes a summary, Clyde keeps it as a
separate thought part in that reply.

Gemini can attach a thought signature to a function call. Gemini requires
that same value when the client returns the tool result. Clyde saves each
signature in its local replay store and restores it only on the matching
call. Parallel calls can include both signed and unsigned calls.
Clyde groups consecutive tool results into one user message for Code Assist.
Each result keeps its call ID and its images in the order the client supplied.

When Code Assist splits function arguments across events, Clyde joins the
string fragments into one JSON object before sending a tool call. The call
keeps its original ID and signature. Clyde reports an error if the stream
changes the call identity or supplies invalid fragments.

For Responses requests, Clyde matches the ordered call IDs, function names,
and arguments against the saved reply. A thread ID limits the lookup to
that thread. Clyde uses the session ID when the client omits the thread ID.
Without either identifier, Clyde requires a unique match from an anonymous
conversation. The match survives a daemon restart.

Clyde includes initial developer instructions in the system prompt. After
the conversation begins, Clyde preserves the position of a developer
message with the `developer` role if Code Assist advertises support for it.
Otherwise, Clyde keeps that message in place as a `user` message wrapped in
`<developer_instructions>` tags.

Clyde keeps reasoning from another provider as plain text.

When Code Assist blocks a prompt, Clyde returns the provider's refusal
message or the block reason. Chat Completions reports `content_filter`.
Responses reports `incomplete` with the same reason. If Code Assist reports
a malformed or unexpected tool call, Clyde returns a provider error and
withholds the call.

Clyde sets `include_thoughts` under `[adapter.antigravity.reasoning]` to
`true` by default so Code Assist returns plaintext thought parts for OpenAI
chat and Responses endpoints. Set `include_thoughts = false` to omit
plaintext thought text.

When Code Assist supplies a continuation token, Clyde can resume from the
checkpoint while the request still has output tokens and continuation
attempts available. A checkpoint must cover every event already sent to
the client. Clyde preserves the original prompt and cache counts and adds
the generated token counts across streams. If a stream cannot continue
after Code Assist reaches a token limit, Clyde reports the length limit.

## Generated files and citations

When Code Assist returns inline media, Clyde saves the original bytes in
the authenticated file store. The reply includes a download link and a
`file_path` annotation with the file ID. A later request can reuse that
ID as an attachment. If Clyde cannot save the file, generation fails.

An image alone counts as output when Code Assist ends the stream with
`[DONE]`. If the stream breaks after Clyde sends a file or citation,
Clyde can resume only from a checkpoint that includes that output.

Chat Completions and Responses include `url_citation` annotations for
web sources. The annotation identifies the cited text using character
offsets. Streaming Responses also emit
`response.output_text.annotation.added` for each source or file.

## Prompt cache keepalives

In `upstream` mode, Clyde can send background requests to keep a chat's
prompt in the Code Assist cache. Each ping requests one output token.
Clyde excludes the reply and its token counts from the client response.
In `cli` mode, only `agy` controls keepalives.

Clyde needs a chat identifier and the provider's settings for the account
and model. Code Assist must enable `enable-prompt-cache-keep-alive` and
set a positive `prompt_cache_keep_alive_max_pings`. If a lookup fails,
Clyde skips keepalives and continues the original request.

Clyde matches model aliases by the provider's model identifier. Model
settings override account settings. If the model ignores a setting,
Clyde excludes it from both sources.

Code Assist normally supplies account settings through `listExperiments`.
When Google enables `use-aicode-mendel`, Clyde requests the AI Code
configuration and uses Code Assist if that lookup fails. Business accounts
use the enterprise project configuration or the pay-as-you-go default
configuration according to the account track.

Clyde can schedule keepalives for a named chat or a recognized reply.
A new anonymous replay record does not start a timer. Clyde cancels
pending pings when Google blocks or fails the request, when the stream
ends early, or when generation stops at its token limit.

The first ping runs 4 minutes and 30 seconds after Code Assist reports
prompt usage, even if the answer is still streaming. If a successful
stream omits prompt usage, Clyde measures from the request start.
Clyde skips a ping more than 15 seconds late. It schedules another only
if the ping reports more cached than uncached prompt tokens and the
provider allows another ping.

A newer turn for the same chat and login profile replaces the previous timer.
Clyde keeps the timer when OAuth renews an access token for the same login.
Changing accounts stops pending pings for that profile. Separate profiles can
use the same chat identifier without canceling each other's pings.
When the chat switches providers, Clyde checks the timers for each Antigravity
profile configured on that listener, including fallback profiles. Clyde stops
each timer for which Code Assist enables `claude-keepalive-stop-on-close`.
Ending one HTTP response does not close the chat. A failed generation, a failed
ping, or a daemon restart ends the pending work.

## Local CLI transport (`agy acp`)

Set `transport = "cli"` under `[adapter.antigravity]` to run Antigravity
requests through a supervised `agy acp --stdio` worker instead of calling
Code Assist over direct HTTP. Direct HTTP (`transport = "upstream"`) remains
the default.

```toml
[adapter.antigravity]
enabled = true
transport = "cli"

[adapter.antigravity.cli]
binary = "agy"
args = []
turn_timeout = "120s"
max_workers = 1
```

Clyde uses the existing Antigravity login and gives each worker a private
data directory. If a worker cannot use that login, check `agy login --status`.
Clyde does not start interactive sign-in. Antigravity writes session databases
even after a session closes. Clyde periodically replaces workers between
requests to release that storage.

Clyde reuses an ACP session under the [CLI conversation rules](compatibility.md#local-cli-predictions).
It disables client filesystem and terminal access. A temporary loopback
MCP server advertises the client's tools. When the model requests a tool,
Clyde returns the call and closes the session and server. Only the client
can execute the requested tool.

If Antigravity cancels a prediction after sending partial text, Clyde reports
an error and closes that session. The next request uses the client’s full
history.

## Wire baseline

Clyde's MITM proxy intercepts native Code Assist requests to
`daily-cloudcode-pa.googleapis.com` and `cloudcode-pa.googleapis.com` under
the `antigravity` drift upstream. On startup, the daemon seeds an initial
`antigravity` baseline when the capture store does not contain one.

When `client_version` is unset, the Antigravity adapter replays the learned
`User-Agent`, `X-Goog-Api-Client`, and `Client-Metadata` headers from that
baseline. Clyde omits `X-Goog-User-Project` on shared consumer projects such
as `aicode-consumers`. When the Antigravity Hub manifest reports a newer
version than the stored baseline, Clyde uses the newer Hub version. Run
`clyde mitm baseline seed --upstream antigravity` to rebuild the baseline
from captured shapes on demand.
