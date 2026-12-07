INSERT INTO legacy_import (
	id,
	cursor_request_id,
	max_request_id,
	rows_imported,
	stop_reason,
	completed
) VALUES (1, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	cursor_request_id = excluded.cursor_request_id,
	max_request_id = excluded.max_request_id,
	rows_imported = excluded.rows_imported,
	stop_reason = excluded.stop_reason,
	completed = excluded.completed
