SELECT requests.status, req_headers, resp_headers, upstream_request_id, bodies.data
FROM requests
JOIN bodies ON bodies.request_row_id = requests.id AND bodies.which = 'response'
WHERE requests.client = 'adapter.antigravity' AND requests.path = ? AND requests.concern = ?
