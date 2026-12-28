INSERT INTO imported_file (id, size, modified_ns) VALUES (1, ?, ?)
ON CONFLICT (id) DO UPDATE SET size = excluded.size, modified_ns = excluded.modified_ns;
