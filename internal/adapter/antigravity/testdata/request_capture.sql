SELECT req_headers, CAST(bodies.data AS TEXT)
FROM requests
JOIN bodies ON bodies.request_row_id = requests.id AND bodies.which = 'request'
WHERE requests.client = 'adapter.antigravity' AND requests.path = ? AND requests.concern = ?
