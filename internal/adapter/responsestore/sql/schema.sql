CREATE TABLE IF NOT EXISTS responses (
    id TEXT PRIMARY KEY,
    expires_at INTEGER NOT NULL,
    input BLOB NOT NULL,
    output BLOB NOT NULL,
    provider TEXT NOT NULL,
    upstream_id TEXT NOT NULL,
    instructions TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS responses_expiration ON responses(expires_at);
