CREATE TABLE IF NOT EXISTS requests (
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
	duration_ms INTEGER NOT NULL DEFAULT 0,
	legacy_request_id INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_requests_legacy_id ON requests(legacy_request_id) WHERE legacy_request_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_requests_ts ON requests(ts);
CREATE INDEX IF NOT EXISTS idx_requests_client ON requests(client);
CREATE INDEX IF NOT EXISTS idx_requests_host ON requests(host);
CREATE INDEX IF NOT EXISTS idx_requests_concern ON requests(concern);
CREATE INDEX IF NOT EXISTS idx_requests_request_id ON requests(request_id);
CREATE INDEX IF NOT EXISTS idx_requests_trace_id ON requests(trace_id);
CREATE INDEX IF NOT EXISTS idx_requests_conversation_id ON requests(conversation_id);
CREATE TABLE IF NOT EXISTS bodies (
	request_row_id INTEGER NOT NULL,
	which TEXT NOT NULL,
	content_type TEXT NOT NULL DEFAULT '',
	is_text INTEGER NOT NULL DEFAULT 0,
	truncated INTEGER NOT NULL DEFAULT 0,
	data BLOB,
	PRIMARY KEY (request_row_id, which)
);
CREATE TABLE IF NOT EXISTS decoded_bodies (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_row_id INTEGER NOT NULL,
	which TEXT NOT NULL,
	format TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT '',
	decode_error TEXT NOT NULL DEFAULT '',
	representation_json BLOB NOT NULL DEFAULT '',
	UNIQUE(request_row_id, which)
);
CREATE INDEX IF NOT EXISTS idx_decoded_bodies_request ON decoded_bodies(request_row_id);
CREATE TABLE IF NOT EXISTS decoded_tool_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	decoded_body_id INTEGER NOT NULL,
	ordering INTEGER NOT NULL DEFAULT 0,
	ordering_text TEXT NOT NULL DEFAULT '',
	call_id TEXT NOT NULL DEFAULT '',
	tool_name TEXT NOT NULL DEFAULT '',
	input_representation TEXT NOT NULL DEFAULT '',
	input_encoding TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_decoded_tool_events_body ON decoded_tool_events(decoded_body_id, ordering);
CREATE TABLE IF NOT EXISTS retention_state (
	id INTEGER PRIMARY KEY CHECK(id=1),
	request_cutoff INTEGER NOT NULL,
	time_cutoff INTEGER NOT NULL,
	initial_complete INTEGER NOT NULL DEFAULT 0
);
