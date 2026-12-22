SELECT req_headers, resp_headers, upstream_request_id, bodies.data
FROM requests
JOIN bodies ON bodies.request_row_id = requests.id AND bodies.which = 'response'
WHERE requests.client = 'adapter.anthropic'
  AND requests.concern = 'adapter.anthropic.quota'
  AND requests.method = 'GET'
  AND requests.path = '/api/oauth/usage'
