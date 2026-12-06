SELECT DISTINCT conversation_id
FROM conversations_fts
WHERE archived != 0;
