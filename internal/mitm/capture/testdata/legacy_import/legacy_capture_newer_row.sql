INSERT INTO requests (id, ts, client, host, method, path, status, request_id, conversation_id)
VALUES (4, 1796557800000000000, 'cursor', 'api.example.test', 'POST', '/v1/four', 200, 'request-4', 'conversation-4');
INSERT INTO bodies (request_row_id, which, content_type, is_text, data)
VALUES
	(4, 'request', 'application/json', 1, CAST('request-4' AS BLOB)),
	(4, 'response', 'application/json', 1, CAST('response-4' AS BLOB));
