# Antigravity backend

Antigravity serves Gemini models on the OpenAI-compatible adapter. Clyde
validates the resolved Gemini model before sending a request.

The model list includes an advertised Antigravity catalog entry only when
the account lists its Gemini wire model. Wildcard routes can match model
IDs that do not have an advertised catalog entry.

## Login and project

Clyde reads the existing Antigravity login from Keychain on macOS. If the
item is absent, Clyde checks the configured credential file or the default
Antigravity token files. Clyde refreshes access tokens in memory. It leaves
the original login unchanged.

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
