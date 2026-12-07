SELECT which, content_type, is_text, truncated, data
FROM bodies
WHERE request_row_id = ?
ORDER BY which
