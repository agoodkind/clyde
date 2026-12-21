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

## Requests and tool calls

Code Assist receives the Gemini request inside an envelope that identifies
the model, project, request, and conversation session. Both streaming and
collected replies use the Code Assist stream. Clyde converts the stream
into the response format the calling client requested.

Clyde resolves the Antigravity client version from `/Applications/Antigravity.app`
when that bundle is installed. When the bundle is absent, Clyde uses
`client_version` from `[adapter.antigravity]`. When both are absent, Clyde
queries the Antigravity Hub release manifest and caches the version in memory
with a built-in minimum version floor.

Gemini can attach an opaque thought signature to a function call. Clyde
stores the signature with that call and restores it when the client
replays the matching reply. The client receives the function call and its
arguments. The signature remains in Clyde's replay store. Reasoning from
another provider remains plain text.

Clyde sets `include_thoughts` under `[adapter.antigravity.reasoning]` to
`true` by default so Code Assist returns plaintext thought parts for OpenAI
chat and Responses endpoints. Set `include_thoughts = false` to omit
plaintext thought text.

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
