INSERT INTO records (conversation_id, occurrence, record) VALUES (?, ?, ?)
ON CONFLICT (conversation_id, occurrence) DO UPDATE SET record = excluded.record;
