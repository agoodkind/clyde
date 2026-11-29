# Clyde testing

Run `make test` to run the default suite. CI enables one positive build tag per
test job. The `clyde_daemon` tag selects daemon tests. The `clyde_backend` tag
selects local backend and status tests. The `clyde_backend_cli` tag selects local
backend CLI tests. The `clyde_unit` tag selects the other default tests.

For a focused run, use the tag for the package under test.

    go test -tags clyde_daemon ./internal/daemon

## Live daemon testing

The live harness validates a change by booting the real daemon in an isolated
sandbox and driving it, so the shipping binary is exercised while your running
daemon stays untouched.

## Overview

The `live` build tag gates the adapter and MITM suite. Each test boots a
throwaway daemon, drives its adapter or MITM listeners,
and shuts it down. Every test confirms the production daemon survived unchanged.

The ordinary reset tests also start an isolated supervisor and worker. Recording
service managers exercise the native installer without contacting launchd or
systemd, and all reset data and service registrations stay under temporary roots.

## Run the suite

    make live

The suite is opt-in and runs only when you ask for it.

## Isolation

Each test gets its own state, config, cache, and runtime directories under a temp
root, reached through `XDG_STATE_HOME`, `XDG_CONFIG_HOME`, `XDG_CACHE_HOME`, and
`XDG_RUNTIME_DIR`. The daemon's socket, capture database, and logs stay inside the
sandbox, and it binds throwaway ports instead of the production defaults. The
production binary and its daemon are never touched.

The sandbox implementation builds those roots and owns the temp-root check.
`clyde daemon sandbox` uses the same implementation, so a suite run and a
hand-run sandbox cannot disagree about what isolation means. The ports below
stay in the suite, which is the only caller that binds any.

## Running a sandbox by hand

    clyde daemon sandbox

That runs one daemon on the same isolated roots, with every listener disabled, and
prints the environment prefix for driving it from a second terminal. It is one
process: ending the command ends the daemon, and it also stops if whatever
launched it dies without signalling it. Pass `--keep` to leave the directories in
place afterwards. Pass `--ingestion-enabled` to offer conversations to the
semantic engine. Pass `--search-enabled` to answer searches from it.

Run the printed prefix followed by `clyde conversation search --limit 20` to browse the
sandbox conversation metadata.

It differs from the suite in one way that matters. The suite boots `clyde daemon
run`, so it gets a supervisor and a worker, because reload and rebind are among
the behaviors it tests. A sandbox never reloads, so it runs the worker directly
and has no supervisor at all.

For performance measurements, copy representative provider artifacts and point
the provider-root overrides at those copies before starting the sandbox. Apply
append, SQLite, metadata, and rotation changes only to copies or private logs.
Keep disabled and explicitly enabled semantic cases separate. For an unavailable
engine fixture, pin the endpoint to an absent Unix socket under the private
runtime root and verify that destination before launch.

Measure unchanged controls more than once before comparing resource use. Each
quiet or active window must include a real metrics-worker pass; its cadence is
five minutes. Record actual source bytes and rows separately from operating
system disk counters. Matching output and quiet logs do not prove zero reads.

## Parallel runs

Several isolated instances run at once, one per worktree or terminal. Each run reads
its ports from environment variables that fall back to the throwaway defaults, so give
concurrent runs distinct values to keep them apart.

| Variable | Default | Listener |
| --- | --- | --- |
| `CLYDE_TEST_ADAPTER_PORT` | 21434 | adapter HTTP |
| `CLYDE_TEST_MITM_PORT` | 58723 | MITM proxy |
| `CLYDE_TEST_CURSOR_PORT` | 21435 | cursor ingress |
| `CLYDE_TEST_TOPOLOGY_PORT` | 21436 | moved adapter port |
| `CLYDE_TEST_MOVED_MITM_PORT` | MITM port plus one | moved MITM port |
| `CLYDE_TEST_CONVERSATION_INGESTION` | false | conversation semantic ingestion_enabled |
| `CLYDE_TEST_CONVERSATION_SEARCH` | false | conversation semantic search_enabled |
| `CLYDE_TEST_COLLECTION_ID` | fresh random id per run | conversation semantic collection_id |

A second run sets a disjoint set before it starts:

    CLYDE_TEST_ADAPTER_PORT=22434 CLYDE_TEST_MITM_PORT=59723 \
    CLYDE_TEST_CURSOR_PORT=22435 CLYDE_TEST_TOPOLOGY_PORT=22436 \
    CLYDE_TEST_MOVED_MITM_PORT=59724 CLYDE_TEST_CONVERSATION_INGESTION=true \
    CLYDE_TEST_CONVERSATION_SEARCH=true \
    CLYDE_TEST_COLLECTION_ID=clyde-live-run-2 make live

## The production-untouched invariant

Each test records the running production daemons before it boots and confirms they
survive the run. It counts only the installed daemon and skips test daemons under temp
paths, so a parallel run cannot trip it by mistake. A failure means the harness
touched a daemon it should not have.

Teardown also kills anything still running the test binary by its temp path,
because a reload- or rebind-spawned worker re-parents to init and escapes the
supervisor's process group. That sweep matches only this run's daemon, never the
installed binary. It stays because the suite boots a supervisor on purpose;
`clyde daemon sandbox` has none and needs no equivalent.

## Preflight

The harness refuses to boot when a port it needs is already in use, when two of its
ports match, or when a sandbox directory sits outside a temp root. Refusing early stops
a run before it collides with another listener or hides a misconfiguration.

## Responses endpoint tests

The live harness runs the adapter and MITM capture store together. It sends
non-streaming and streaming `/v1/responses` requests through the real daemon to a
local passthrough upstream, then polls the isolated capture database for matching
adapter ingress and passthrough egress rows.

The [live Responses tests](../../test/live/responses_live_test.go) verify transparent
request fields, response bodies and headers, incremental lifecycle frames, and the
absence of the Chat `[DONE]` sentinel. They also keep a Responses stream active while
a reload-routed config edit waits for quiet, then confirm the reload proceeds after
the stream completes.

Ordinary test runs still cover the handler and compatibility contracts through the
[streaming writer tests](../../internal/adapter/responses_writer_test.go),
[response object tests](../../internal/adapter/openai/responses_response_test.go),
[compat warning surfaces test](../../internal/adapter/server_responses_compat_test.go),
and [compat catalog tests](../../internal/adapter/compat/compat_test.go).

## Run the OpenAI SDK smoke test

The SDK smoke test runs the official OpenAI Python SDK against the generic OpenAI listener and a local Codex upstream. It validates every response and stream event with the SDK's Pydantic models. It skips unless `CLYDE_OPENAI_SDK_PYTHON` is set.

1. Create a virtual environment outside the repository and install the SDK:

       uv venv "${TMPDIR:-/tmp}/openai-sdk"
       uv pip install --python "${TMPDIR:-/tmp}/openai-sdk/bin/python" openai

2. Run the test with the interpreter path:

       CLYDE_OPENAI_SDK_PYTHON="${TMPDIR:-/tmp}/openai-sdk/bin/python" go test -tags clyde_unit ./internal/adapter/ -run TestOpenAISDKSmoke -v

The [OpenAI conformance matrix](../adapter/openai-conformance.md) records the SDK version the matrix was checked against.

## Native Codex Responses validation

Native route tests use a real HTTP boundary and SQLite capture database. They
verify raw forwarding, OAuth replacement, compaction, streaming, and four
redacted capture stages. The runtime test also starts the adapter with MITM
disabled and confirms that `capture_ingress` still opens the shared database.

For hands-on validation, run `clyde daemon sandbox --keep`. Use only the printed
sandbox roots and a temporary capture database. Configure the sandbox adapter,
then run a real Codex client through it for a normal tool turn and a forced
compaction turn. Inspect the four capture stages before stopping the sandbox.
Do not restart or reconfigure the production daemon.
