CREATE TABLE IF NOT EXISTS wire_heal_rules (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	provider TEXT NOT NULL DEFAULT '',
	upstream TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	flavor_slug TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT '',
	target TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	baseline_updated_at INTEGER NOT NULL DEFAULT 0,
	first_seen INTEGER NOT NULL DEFAULT 0,
	last_seen INTEGER NOT NULL DEFAULT 0,
	hit_count INTEGER NOT NULL DEFAULT 0,
	UNIQUE(provider, upstream, model, flavor_slug, kind, target)
);
CREATE INDEX IF NOT EXISTS idx_wire_heal_rules_lookup
	ON wire_heal_rules(provider, upstream, model, flavor_slug);
