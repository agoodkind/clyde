# Conversations

Clyde reads raw conversation artifacts from registered providers so users can
inspect, search, and export provider-owned transcripts without changing those
provider files.

Providers store conversations in transcript files or SQLite databases. Clyde
opens provider databases read-only, and both Cursor and Gemini use more than
one store. See [Cursor stores](cursor/stores.md) and
[Gemini stores](gemini/stores.md).

## Model

Clyde treats each provider artifact as one conversation record. A record stores
metadata such as provider, native id, title, workspace root, artifact path,
artifact kind, model, creation time, update time, size, archive state, and
resolved fork lineage when the index can resolve it.

Clyde reads provider artifacts only. It does not create, rename, resume,
compact, wrap, or mutate a provider's sessions, and it opens provider databases
read-only because the application that owns them may be running.

## IDs

Conversation ids combine the provider label and native id, such as
`copilot:<session-id>`. Clyde uses `artifact:<path-hash>` when a provider id is
not available.

CLI and MCP calls use `conversation_id` for this value. Most conversation tools
also accept a native id, title, or artifact path as a resolver input, but the
derived conversation id is the durable reference to store in notes, scripts, and
follow-up commands.

## Indexing

The daemon loads the last completed conversation cache at startup, then refreshes
conversation metadata in a debounced background worker. Cached listing and status
reads do not start scans. Explicit refreshes wait for any refresh already running.

A command can read stale cache data while a refresh is running. Unchanged passes
do not write to the cache. A changed pass writes only the changed records, file
stamps, and append positions, in one transaction. Refreshes do not change provider
files, and daemon shutdown and reload cancel and join the worker.

The cache and the history of observed request ids are two SQLite databases. The
history is in the state folder, and a hard reset does not delete it. A power
failure can lose the last writes of both databases without damaging them. When a
database is damaged, the next refresh replaces it. Clyde rebuilds the cache from
the provider files. It renames a damaged history database, which adds `.damaged`
to the file name.

Earlier versions store both in JSON files. Clyde imports these files and does not
change or delete them. After a downgrade, the earlier version starts from its JSON
files as they were at the upgrade and scans the transcripts that changed since
then. The next upgrade imports request ids that the earlier version added.

Cursor parent transcripts reuse decoded headers and resume links in memory. A
normal append reads from the last complete record; an unfinished final line waits
for the next append. Truncation or a detected file replacement rebuilds that
transcript's derived state. Process startup rebuilds this in-memory continuation
as needed. Only the current cache format is supported after the upgrade reset.

Semantic ingestion and search are independent opt-ins. Milvus is the default
store; the [local store how-to guide](conversations/local.md) gives the steps to
select the optional local store running inside the daemon. Raw listing, reading,
context, and export remain available with both off. Search can use previously
indexed conversations while ingestion is off. An unavailable engine leaves raw
operations available and retries its connection in the background.

`conversation.include_subagent_conversations` controls whether Clyde offers new
or changed subagent transcripts for semantic ingestion. Disabling this setting
does not remove previously ingested content from semantic search.

Ingestion prepares one batch of whole conversations per worker pass and waits
while the preceding engine job runs. A conversation larger than the preparation
target travels alone. Larger backlogs therefore span multiple worker intervals;
batching does not bound the memory needed to read one large conversation. Changed
projected metadata is delivered even when the message text stays the same.

When a Claude transcript grows, ingestion verifies a digest of the bytes that it
parsed earlier and parses only the new lines. It parses the whole transcript when
the digest, workspace, archive state, or parent changed. The daemon keeps this
state in bounded memory, and the first load after a start is a full parse. Every
load is a full parse when the content selection includes tool outputs.

## Reading

Raw listing, info, single-conversation search, title matching, and export always
include available subagent transcripts. Raw lookup accepts a conversation ID,
native Agent ID, artifact path, or provider Request ID.

Use `clyde conversation info CONVERSATION_ID` before exporting when you need
static metadata or compaction segment numbers. The info command prints record
metadata, message counts, tool counts, compaction count, and the segment stack.

Use `clyde conversation export CONVERSATION_ID --only chat --full-history --stdout`
to read a transcript. Use `clyde conversation search CONVERSATION_ID` with
`--around MESSAGE_INDEX --window N` to read a context window.

Use `clyde conversation search --query QUERY` to search the indexed corpus. Add
`CONVERSATION_ID` before `--query` to search one conversation. The bare
`clyde conversation search` command prints help. Use a flag such as `--limit 20`
or `--provider zed` without a query or conversation ID to browse conversation
metadata. Search returns excerpts and result ids; export is the portable
transcript path.

## Compaction Segments

A compaction segment is an exportable span in a conversation. When a segment has
a starting summary, the segment starts with that summary and includes the
messages after it until the next newer summary starts.

Segment numbers count from newest to oldest:

- Segment `0` is the latest compaction summary through the latest message.
- Segment `1` is the previous compaction summary through the message before
  segment `0`.
- Higher segment numbers continue toward older conversation history.
- The oldest segment has no starting summary when it begins at the start of the
  conversation.
- A conversation with no compaction has one segment, `0`, with no starting
  summary.

Export selectors count from newest to oldest. Export output remains
chronological.

For a conversation with two compactions, the chronological shape is:

```text
oldest messages | segment 2 | segment 1 summary and messages | segment 0 summary and latest messages
```

The segment stack in `conversation info` is printed newest first as `0`, `1`,
`2`, and so on. Each segment row shows whether it has a starting summary, its
start message index, its end message index, its summary timestamp when present,
its visible message count, its tool call count, and the export selector for that
segment.

Message indexes are zero-based. `start_message_index` is included in the
segment. `end_message_index` is excluded from the segment.

The visible message count for each segment excludes compaction metadata messages
and meta-only messages. The count does not depend on content kinds and can
differ from the count used by `--last-n`.

## Export Selection

`clyde conversation export` includes segment `0` by default. This default keeps
the latest compaction summary and the messages after it.

Use `--include-compactions SELECTOR` to choose segments:

- `--include-compactions 0` exports the latest segment.
- `--include-compactions 0,1` exports segments `1` and `0`.
- `--include-compactions 0..2` exports segments `2`, `1`, and `0`.
- `--include-compactions all` exports every segment.

Use `--full-history` as readable sugar for `--include-compactions all`.

Unknown or out-of-range selectors fail with the available range, such as
`conversation has compaction segments 0..2`.

Use `--roles user` to export only user messages. Separate multiple roles with
commas. Clyde applies this filter before counting messages for `--last-n`
and omits saved compaction summaries and context when filtering by role.

Use `--last-n N` to keep the last `N` messages that render content under the
requested content kinds after segment selection. The export counts backward from
the newest selected message and renders from the first kept message forward.
Meta-only messages do not count. Compaction metadata messages do not count under
any content selection, including `system_messages` and `all`. For example,
`chat` counts chat messages but not messages containing only tool calls or
thinking. `chat,tools` also counts tool call messages. When a kept segment has a
starting summary, the export includes it unless a role filter applies. The summary does not count
toward `last_n`.

Use `--copy` on macOS to send the export body to `pbcopy`. Clipboard copy
requires macOS. The terminal
prints the resolved conversation ID and available metadata under
`conversation`. It lists counts for the full conversation and for the content
and segments selected for export. When a line or token limit trims the
rendered text, the selected counts reflect the selection before trimming.
The `final` section reports the size of the copied output.

Use `clyde conversation export tail CONVERSATION_ID --last-n N` to write dense
Markdown to stdout. Tail selects segment `0` and includes `chat,tools`. The
`--last-n` count includes chat messages and tool call messages. Messages with
neither chat text nor tool calls do not count.

## Examples

Inspect static metadata and available segments:

```bash
clyde conversation info claude:1a2b3c
```

Export the latest compaction segment:

```bash
clyde conversation export claude:1a2b3c --only chat --stdout
```

Export the latest three segments and keep the last 50 visible messages:

```bash
clyde conversation export claude:1a2b3c --only chat,tools --include-compactions 0..2 --last-n 50 --stdout
```

Export every segment and copy the body on macOS:

```bash
clyde conversation export claude:1a2b3c --all --full-history --copy
```

Export a dense tail:

```bash
clyde conversation export tail claude:1a2b3c --last-n 20
```

## MCP

The MCP server uses the same operation registry as the CLI for conversation
operations. Use `clyde_conversation_info` to inspect metadata and the segment
stack. Use `clyde_export_transcript` to export transcript content.

`clyde_export_transcript` accepts `include_compactions`, `full_history`, `roles`, and
`last_n` with the same segment selection rules as the CLI.
MCP returns the body inline when `output` is omitted or set to `-` and the body
is at most 32768 bytes. For larger inline exports, the server writes the complete
body to a private temporary file and returns its absolute path and byte count.
An explicit absolute `output` path receives the complete body, and the result
returns only the path and byte count. The `stdout` parameter also selects inline
output and conflicts with an output file path. A write failure returns an MCP
tool error with the path. Saved compaction context follows the same content kinds
as ordinary messages.

If an encoded MCP response exceeds 8 MiB, Clyde returns a short error and
keeps the connection open.

For a compact summary with a framed pre-compaction transcript, CLI and MCP exports include the summary prose outside the transcript. The selected content kinds control which transcript segments the export includes.

Transcript selection:

| Content kind | Transcript segments |
| --- | --- |
| `chat` | Chat segments |
| `thinking` | Thinking segments |
| Any tool kind | Tool calls |
| `tool_outputs` | Tool calls and tool outputs |
| `system_prompts` | System segments |
| `raw_json_metadata` | Other segments |

A content filtered export recovers segment kinds for an unframed transcript from recorded source evidence. For Claude transcripts, the export uses request replay. If Claude Code changed the spacing in a version 2 transcript, Clyde compares the complete saved transcript with a reconstruction from the original content. A fork can use its parent’s records when both transcripts contain the same summary ID and text. For a Codex part with the `clyde.pre_compaction_transcript.v2` marker, the export uses the original typed rollout items or a complete capture.

A Codex item without this marker remains ordinary text unless a complete capture shows that Clyde appended the transcript. An exact match with rollout text does not prove that Clyde generated the text.

When an export proves that Clyde generated a transcript but cannot recover its segment kinds, a content filtered export fails with an error that identifies the conversation and the summary or live message. The export does not write any output.

Selecting `all` in the CLI or `only: ["all"]` through MCP exports the original text unchanged.

Exports do not read ordinary user messages as transcripts, even when those messages quote transcript tags, `### System`, or JSON.

`conversation export tail` is a CLI shortcut. MCP clients can request the same
range and use the same message count by calling `clyde_export_transcript` with
`include_compactions: "0"`, `last_n`, `format: "markdown"`,
`whitespace: "dense"`, and `only: ["chat", "tools"]`.
