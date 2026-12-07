SELECT
	ordering,
	{{ordering_text}},
	call_id,
	tool_name,
	input_representation,
	{{input_encoding}}
FROM decoded_tool_events
WHERE decoded_body_id = ?
ORDER BY id
