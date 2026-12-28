INSERT INTO scan_states (artifact_path, state) VALUES (?, ?)
ON CONFLICT (artifact_path) DO UPDATE SET state = excluded.state;
