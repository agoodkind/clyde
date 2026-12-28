INSERT INTO stamps (artifact_path, selector, stamp) VALUES (?, ?, ?)
ON CONFLICT (artifact_path, selector) DO UPDATE SET stamp = excluded.stamp;
