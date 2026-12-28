INSERT INTO refresh (id, revision, completed_at) VALUES (1, ?, ?)
ON CONFLICT (id) DO UPDATE SET revision = excluded.revision, completed_at = excluded.completed_at;
