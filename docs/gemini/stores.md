# Gemini and Antigravity stores

Clyde reads conversation artifacts from local Antigravity installations and
standalone `@google/gemini-cli` installations under `~/.gemini` (or
`CLYDE_GEMINI_HOME` when set). Clyde reads provider files only and does not
write, migrate, or checkpoint any Gemini or Antigravity store.

## Store roots and deduplication

Antigravity stores conversations under three application directories beneath
`~/.gemini`:

1. `~/.gemini/antigravity-cli`
2. `~/.gemini/antigravity`
3. `~/.gemini/antigravity-ide`

Migrations such as `.ide_migration` can copy the same conversation UUID into
more than one root. Clyde deduplicates Antigravity conversations by UUID across
all three roots. When multiple artifacts share one UUID, Clyde selects the
strongest artifact kind in this order:

1. SQLite trajectory database (`conversations/<uuid>.db`)
2. Brain JSONL transcript (`brain/<uuid>/.system_generated/logs/transcript_full.jsonl` or `transcript.jsonl`)
3. Legacy overview log (`brain/<uuid>/.system_generated/logs/overview.txt`)

When two roots provide the same artifact kind for one UUID, Clyde prefers the
larger file stamp, then the newer modification time, then the higher-priority
root (`antigravity-cli`, then `antigravity`, then `antigravity-ide`).

Standalone `@google/gemini-cli` stores chats under
`~/.gemini/tmp/<project>/chats/session-*.jsonl` and `session-*.json`, with a
sibling `.project_root` file that records the workspace directory.

## Antigravity SQLite trajectories

Modern Antigravity releases store each conversation in
`conversations/<uuid>.db` with protobuf wire blobs across five tables:

- `trajectory_meta` stores `trajectory_id` and `cascade_id`.
- `trajectory_metadata_blob` stores workspace URIs, git branch metadata,
  creation time, and project metadata.
- `parent_references` stores fork lineage (`ParentTrajectoryID`,
  `BranchStepIndex`, and `ParentCascadeID`).
- `gen_metadata` stores model slugs, display names, token counts, Google
  response IDs, and key-value pairs including `request_id` (`<uuid>-<step>`).
- `steps` stores ordered step rows (`USER_INPUT`, `PLANNER_RESPONSE`,
  `ERROR`, `CHECKPOINT`, `SYSTEM_MESSAGE`, and `GENERIC` tool results).

Clyde opens every SQLite database read-only. When a database does not have a
non-empty `-wal` file, Clyde passes `immutable=1` so SQLite does not create
`-shm` or `-wal` files in `~/.gemini`. When an active `-wal` file is present,
Clyde opens the database read-only without `immutable=1` so queries read
uncheckpointed writes, and Clyde combines the main database and `-wal` file
size and modification time into the discovery stamp.

## Companion logs, annotations, and legacy artifacts

Antigravity writes companion logs under `brain/<uuid>/.system_generated/logs/`:

- `transcript_full.jsonl` and `transcript.jsonl` provide companion text for
  system messages, injected `<USER_REQUEST>` wrappers, and tool results.
- `.system_generated/steps/<step-index>/output.txt` stores full stdout when
  Antigravity truncates inline tool outputs.
- `.system_generated/subagents/<child-uuid>.json` links spawned subagent
  conversations to the parent UUID.
- `overview.txt` provides readable turns for legacy April 2026 Antigravity
  conversations when the sibling `.pb` file is opaque.

Antigravity also stores user-edited titles and archive flags in
`annotations/<uuid>.pbtxt` and `conversation_summaries.db`. Clyde checks both
sources during discovery and marks a candidate with `MetadataChanged` when
archive status, title, or parent lineage changes.

## Provider ID, aliases, compaction, and request lookup

All Antigravity and standalone Gemini CLI artifacts index under the canonical
provider `gemini`, with derived IDs in the form `gemini:<native-id>`. Provider
filters accept `gemini`, `gemini-cli`, `agy`, `antigravity`,
`antigravity-cli`, and `antigravity-ide`.

`CHECKPOINT` steps in Antigravity trajectories and brain transcripts map to
Clyde `CompactionKindSummary` compaction checkpoints, enabling segment-aware
`conversation info` and `conversation export` selectors.

Request ID resolution supports Antigravity per-step request IDs
(`<uuid>-<step>`), trajectory UUIDs, Google response IDs, and error request
IDs. Bounded live lookups inspect the direct trajectory database inferred from
a UUID prefix plus known forked descendants. Full scans (`AllowFullScan`)
search every deduplicated Antigravity SQLite trajectory database. When more
than one conversation stores the same pre-fork request ID, lookup reports
`ambiguous_conversation` rather than guessing.
