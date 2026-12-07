CREATE TABLE IF NOT EXISTS drift_shapes (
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
CREATE INDEX IF NOT EXISTS idx_drift_shapes_upstream ON drift_shapes(upstream, last_seen);
CREATE TABLE IF NOT EXISTS baselines (
	upstream TEXT PRIMARY KEY,
	snapshot TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS baseline_diffs (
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
CREATE INDEX IF NOT EXISTS idx_baseline_diffs_upstream ON baseline_diffs(upstream);
CREATE TABLE IF NOT EXISTS drift_checks (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	upstream TEXT NOT NULL DEFAULT '',
	ts INTEGER NOT NULL DEFAULT 0,
	diverged INTEGER NOT NULL DEFAULT 0,
	summary TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_drift_checks_upstream ON drift_checks(upstream, ts);
