SELECT cursor_request_id, max_request_id, rows_imported, stop_reason, completed
FROM legacy_import
WHERE id = 1
