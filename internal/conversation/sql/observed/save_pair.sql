INSERT INTO observed_requests (request_id, conversation_id) VALUES (?, ?)
ON CONFLICT (request_id, conversation_id) DO NOTHING;
