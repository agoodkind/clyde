INSERT INTO trajectory_meta (trajectory_id, cascade_id) VALUES (?, ?);
INSERT INTO trajectory_metadata_blob (id, data) VALUES ('main', ?);
INSERT INTO gen_metadata (idx, data) VALUES (0, ?);
INSERT INTO steps (idx, step_type, status, metadata, step_payload) VALUES
    (0, 14, 3, ?, ?),
    (1, 15, 3, ?, ?);
