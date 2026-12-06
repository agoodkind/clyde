SELECT 'step_meta' AS kind, metadata AS blob
FROM steps
WHERE instr(CAST(metadata AS TEXT), ?) > 0
UNION ALL
SELECT 'step_err' AS kind, step_payload AS blob
FROM steps
WHERE step_type = 17 AND instr(CAST(step_payload AS TEXT), ?) > 0;
