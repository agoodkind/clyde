CREATE TABLE observed_requests (
	request_id TEXT NOT NULL,
	conversation_id TEXT NOT NULL,
	PRIMARY KEY (request_id, conversation_id)
) WITHOUT ROWID;
CREATE TABLE imported_file (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	size INTEGER NOT NULL,
	modified_ns INTEGER NOT NULL
);
