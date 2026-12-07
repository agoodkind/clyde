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
	call_id TEXT NOT NULL DEFAULT '',
	tool_name TEXT NOT NULL DEFAULT '',
	input_representation TEXT NOT NULL DEFAULT ''
);
INSERT INTO requests (id, ts, client, host, method, path, status, request_id)
VALUES (1, 1796555100000000000, 'cursor', 'api.example.test', 'POST', '/v1/old', 200, 'request-old');
INSERT INTO bodies (request_row_id, which, content_type, is_text, data)
VALUES
	(1, 'request', 'application/json', 1, CAST('request-old' AS BLOB)),
	(1, 'response', 'application/json', 1, CAST('response-old' AS BLOB));
INSERT INTO decoded_bodies (id, request_row_id, which, format, status, representation_json)
VALUES (4, 1, 'request', 'format-old', 'success', CAST('{}' AS BLOB));
INSERT INTO decoded_tool_events (id, decoded_body_id, ordering, call_id, tool_name)
VALUES (11, 4, 5, 'call-old', 'read_file');
