SELECT
	requests.legacy_request_id,
	requests.request_id,
	requests.conversation_id,
	request_body.data,
	response_body.data,
	decoded_bodies.format,
	decoded_tool_events.call_id,
	decoded_tool_events.ordering_text,
	decoded_tool_events.input_encoding
FROM requests
JOIN bodies AS request_body
	ON request_body.request_row_id = requests.id AND request_body.which = 'request'
JOIN bodies AS response_body
	ON response_body.request_row_id = requests.id AND response_body.which = 'response'
JOIN decoded_bodies ON decoded_bodies.request_row_id = requests.id
JOIN decoded_tool_events ON decoded_tool_events.decoded_body_id = decoded_bodies.id
ORDER BY requests.legacy_request_id DESC
