CREATE TABLE drift_shapes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	provider TEXT NOT NULL DEFAULT '',
	upstream TEXT NOT NULL DEFAULT '',
	fingerprint TEXT NOT NULL DEFAULT '',
	first_seen INTEGER NOT NULL DEFAULT 0,
	last_seen INTEGER NOT NULL DEFAULT 0,
	seen_count INTEGER NOT NULL DEFAULT 0,
	method TEXT NOT NULL DEFAULT '',
	path TEXT NOT NULL DEFAULT '',
	url TEXT NOT NULL DEFAULT '',
	request_headers TEXT NOT NULL DEFAULT '',
	request_body TEXT NOT NULL DEFAULT '',
	billing_attestation TEXT NOT NULL DEFAULT '',
	request_features TEXT NOT NULL DEFAULT '',
	UNIQUE(upstream, fingerprint)
);
CREATE TABLE baselines (
	upstream TEXT PRIMARY KEY,
	snapshot TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE baseline_diffs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	upstream TEXT NOT NULL DEFAULT '',
	flavor TEXT NOT NULL DEFAULT '',
	category TEXT NOT NULL DEFAULT '',
	field TEXT NOT NULL DEFAULT '',
	before_value TEXT NOT NULL DEFAULT '',
	after_value TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	first_seen INTEGER NOT NULL DEFAULT 0,
	last_seen INTEGER NOT NULL DEFAULT 0,
	seen_count INTEGER NOT NULL DEFAULT 0,
	UNIQUE(upstream, flavor, category, field, before_value, after_value)
);
INSERT INTO drift_shapes (provider, upstream, fingerprint, first_seen, last_seen, seen_count, method, path)
VALUES ('claude', 'claude-code', 'legacy-shape', 1700000000000000000, 1700000060000000000, 7, 'POST', '/v1/messages');
INSERT INTO baselines (upstream, snapshot, updated_at)
VALUES ('claude-code', '{"upstream":{"name":"claude-code"},"flavors":[]}', 1700000000000000000);
INSERT INTO baseline_diffs (upstream, flavor, category, field, reason, first_seen, last_seen, seen_count)
VALUES ('claude-code', 'claude-cli', 'header_extra', 'x-legacy', 'extra', 1700000000000000000, 1700000000000000000, 2);
