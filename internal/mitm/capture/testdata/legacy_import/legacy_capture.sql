CREATE TABLE requests (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	ts INTEGER NOT NULL,
	client TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '',
	concern TEXT NOT NULL DEFAULT '',
	host TEXT NOT NULL DEFAULT '',
	method TEXT NOT NULL DEFAULT '',
	path TEXT NOT NULL DEFAULT '',
	status INTEGER NOT NULL DEFAULT 0,
	request_id TEXT NOT NULL DEFAULT '',
	upstream_request_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	conversation_id TEXT NOT NULL DEFAULT '',
	conversation_source TEXT NOT NULL DEFAULT '',
	trace_id TEXT NOT NULL DEFAULT '',
	req_headers TEXT NOT NULL DEFAULT '',
	resp_headers TEXT NOT NULL DEFAULT '',
	req_content_type TEXT NOT NULL DEFAULT '',
	resp_content_type TEXT NOT NULL DEFAULT '',
	req_bytes INTEGER NOT NULL DEFAULT 0,
	resp_bytes INTEGER NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE bodies (
	request_row_id INTEGER NOT NULL,
	which TEXT NOT NULL,
	content_type TEXT NOT NULL DEFAULT '',
	is_text INTEGER NOT NULL DEFAULT 0,
	truncated INTEGER NOT NULL DEFAULT 0,
	data BLOB,
	PRIMARY KEY (request_row_id, which)
);
CREATE TABLE decoded_bodies (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_row_id INTEGER NOT NULL,
	which TEXT NOT NULL,
	format TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT '',
	decode_error TEXT NOT NULL DEFAULT '',
	representation_json BLOB NOT NULL DEFAULT '',
	UNIQUE(request_row_id, which)
);
CREATE TABLE decoded_tool_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	decoded_body_id INTEGER NOT NULL,
	ordering INTEGER NOT NULL DEFAULT 0,
	ordering_text TEXT NOT NULL DEFAULT '',
	call_id TEXT NOT NULL DEFAULT '',
	tool_name TEXT NOT NULL DEFAULT '',
	input_representation TEXT NOT NULL DEFAULT '',
	input_encoding TEXT NOT NULL DEFAULT ''
);
CREATE TABLE retention_state (
	id INTEGER PRIMARY KEY CHECK(id=1),
	request_cutoff INTEGER NOT NULL,
	time_cutoff INTEGER NOT NULL,
	initial_complete INTEGER NOT NULL DEFAULT 0
);
INSERT INTO requests (id, ts, client, host, method, path, status, request_id, conversation_id)
VALUES
	(1, 1796552100000000000, 'cursor', 'api.example.test', 'POST', '/v1/one', 200, 'request-1', 'conversation-1'),
	(2, 1796555100000000000, 'cursor', 'api.example.test', 'POST', '/v1/two', 200, 'request-2', 'conversation-2'),
	(3, 1796557200000000000, 'cursor', 'api.example.test', 'POST', '/v1/three', 200, 'request-3', 'conversation-3');
INSERT INTO bodies (request_row_id, which, content_type, is_text, data)
VALUES
	(1, 'request', 'application/json', 1, CAST('request-1' AS BLOB)),
	(1, 'response', 'application/json', 1, CAST('response-1' AS BLOB)),
	(2, 'request', 'application/json', 1, CAST('request-2' AS BLOB)),
	(2, 'response', 'application/json', 1, CAST('response-2' AS BLOB)),
	(3, 'request', 'application/json', 1, CAST('request-3' AS BLOB)),
	(3, 'response', 'application/json', 1, CAST('response-3' AS BLOB));
INSERT INTO decoded_bodies (id, request_row_id, which, format, status, representation_json)
VALUES
	(7, 1, 'request', 'format-1', 'success', CAST('{}' AS BLOB)),
	(8, 2, 'request', 'format-2', 'success', CAST('{}' AS BLOB)),
	(9, 3, 'request', 'format-3', 'success', CAST('{}' AS BLOB));
INSERT INTO decoded_tool_events (id, decoded_body_id, ordering, ordering_text, call_id, tool_name, input_encoding)
VALUES
	(20, 7, 1, '1', 'call-1', 'read_file', 'json'),
	(21, 8, 2, '2', 'call-2', 'read_file', 'json'),
	(22, 9, 3, '3', 'call-3', 'read_file', 'json');
