SELECT
  conversation_id,
  title,
  preview,
  step_count,
  CAST(last_modified_time AS TEXT),
  workspace_uris,
  status,
  source,
  project_id,
  agent_name,
  parent_conversation_id,
  nesting_depth,
  CAST(last_user_input_time AS TEXT),
  app_data_dir
FROM conversation_summaries;
