PRAGMA journal_mode=WAL;
CREATE TABLE conversation_summaries (
  conversation_id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT '',
  preview TEXT NOT NULL DEFAULT '',
  step_count INTEGER NOT NULL DEFAULT 0,
  last_modified_time TEXT NOT NULL DEFAULT '',
  workspace_uris TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT '',
  source TEXT NOT NULL DEFAULT '',
  project_id TEXT NOT NULL DEFAULT '',
  agent_name TEXT NOT NULL DEFAULT '',
  parent_conversation_id TEXT NOT NULL DEFAULT '',
  nesting_depth INTEGER NOT NULL DEFAULT 0,
  last_user_input_time TEXT NOT NULL DEFAULT '',
  app_data_dir TEXT NOT NULL DEFAULT ''
);
CREATE TABLE conversations_fts (
  conversation_id TEXT,
  archived INTEGER NOT NULL DEFAULT 0
);
INSERT INTO conversation_summaries (
  conversation_id, title, preview, step_count, last_modified_time,
  workspace_uris, status, source, project_id, agent_name,
  parent_conversation_id, nesting_depth, last_user_input_time, app_data_dir
) VALUES (
  'conv-1', 'Summary Title', 'preview text', 12, '2026-12-06T02:00:00Z',
  '["file:///Users/alice/repo"]', 'CASCADE_RUN_STATUS_IDLE',
  'CORTEX_TRAJECTORY_SOURCE_CLI', 'default-cli-project', '',
  '', 0, '2026-12-06T01:55:00Z', 'antigravity-cli'
);
INSERT INTO conversation_summaries (
  conversation_id, title, preview, step_count, last_modified_time,
  workspace_uris, status, source, project_id, agent_name,
  parent_conversation_id, nesting_depth, last_user_input_time, app_data_dir
) VALUES (
  'conv-sub', '', '', 5, '2026-12-06T02:01:00Z',
  '["file:///Users/alice/repo"]', 'CASCADE_RUN_STATUS_IDLE',
  '', 'default-cli-project', 'research',
  'conv-1', 1, '2026-12-06T02:00:00Z', 'antigravity-cli'
);
INSERT INTO conversations_fts (conversation_id, archived) VALUES ('conv-1', 1);
INSERT INTO conversations_fts (conversation_id, archived) VALUES ('conv-sub', 0);
