SELECT id, which, format, status, decode_error, representation_json
FROM decoded_bodies
WHERE request_row_id = ?
ORDER BY id
