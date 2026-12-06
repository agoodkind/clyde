CREATE TABLE IF NOT EXISTS trajectory_meta (
    trajectory_id TEXT PRIMARY KEY,
    cascade_id TEXT,
    trajectory_type INTEGER,
    source INTEGER
);

CREATE TABLE IF NOT EXISTS trajectory_metadata_blob (
    id TEXT PRIMARY KEY,
    data BLOB
);

CREATE TABLE IF NOT EXISTS parent_references (
    idx INTEGER PRIMARY KEY,
    data BLOB
);

CREATE TABLE IF NOT EXISTS gen_metadata (
    idx INTEGER PRIMARY KEY,
    data BLOB,
    size INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS steps (
    idx INTEGER PRIMARY KEY,
    step_type INTEGER NOT NULL DEFAULT 0,
    status INTEGER NOT NULL DEFAULT 0,
    has_subtrajectory NUMERIC NOT NULL DEFAULT false,
    metadata BLOB,
    error_details BLOB,
    permissions BLOB,
    task_details BLOB,
    render_info BLOB,
    step_payload BLOB,
    step_format INTEGER NOT NULL DEFAULT 0
);
