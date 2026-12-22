SELECT req_headers || resp_headers || upstream_request_id || bodies.data
FROM requests
JOIN bodies ON bodies.request_row_id = requests.id AND bodies.which = 'response'
WHERE requests.client = 'adapter.codex' AND requests.path = '/backend-api/wham/usage'
  AND requests.concern = 'adapter.codex.quota' AND requests.status = 200
