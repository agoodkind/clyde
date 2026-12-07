SELECT
	id,
	ts,
	client,
	provider,
	concern,
	host,
	method,
	path,
	status,
	request_id,
	upstream_request_id,
	session_id,
	{{conversation_id}},
	{{conversation_source}},
	trace_id,
	req_headers,
	resp_headers,
	req_content_type,
	resp_content_type,
	req_bytes,
	resp_bytes,
	duration_ms
FROM requests
WHERE id < ?
ORDER BY id DESC
LIMIT ?
