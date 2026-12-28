CREATE TABLE records (
	conversation_id TEXT NOT NULL,
	occurrence INTEGER NOT NULL,
	record TEXT NOT NULL,
	PRIMARY KEY (conversation_id, occurrence)
);
CREATE TABLE stamps (
	artifact_path TEXT NOT NULL,
	selector TEXT NOT NULL,
	stamp TEXT NOT NULL,
	PRIMARY KEY (artifact_path, selector)
) WITHOUT ROWID;
CREATE TABLE scan_states (
	artifact_path TEXT NOT NULL PRIMARY KEY,
	state TEXT NOT NULL
) WITHOUT ROWID;
CREATE TABLE refresh (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	revision TEXT NOT NULL,
	completed_at TEXT NOT NULL
);
