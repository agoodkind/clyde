INSERT INTO trajectory_meta (trajectory_id, cascade_id, trajectory_type, source)
VALUES (?, ?, 4, 1);
INSERT INTO trajectory_metadata_blob (id, data) VALUES ('main', ?);
INSERT INTO parent_references (idx, data) VALUES (0, ?);
INSERT INTO gen_metadata (idx, data, size) VALUES (0, ?, 0);
INSERT INTO steps (idx, step_type, status, metadata, step_payload) VALUES (0, 14, 3, ?, ?);
INSERT INTO steps (idx, step_type, status, metadata, step_payload) VALUES (1, 15, 3, ?, ?);
INSERT INTO steps (idx, step_type, status, metadata, step_payload) VALUES (2, 132, 3, ?, ?);
INSERT INTO steps (idx, step_type, status, metadata, step_payload) VALUES (3, 23, 3, ?, ?);
INSERT INTO steps (idx, step_type, status, metadata, step_payload) VALUES (4, 17, 3, ?, ?);
