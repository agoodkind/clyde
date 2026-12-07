CREATE TABLE IF NOT EXISTS legacy_import (
	id INTEGER PRIMARY KEY CHECK(id=1),
	cursor_request_id INTEGER,
	max_request_id INTEGER,
	rows_imported INTEGER NOT NULL DEFAULT 0,
	stop_reason TEXT NOT NULL DEFAULT '',
	completed INTEGER NOT NULL DEFAULT 0
);
