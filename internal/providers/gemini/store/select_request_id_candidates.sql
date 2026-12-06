SELECT 'gen', data
FROM gen_metadata
WHERE instr(CAST(data AS BLOB), CAST(? AS BLOB)) > 0
UNION ALL
SELECT 'step_meta', metadata
FROM steps
WHERE instr(CAST(metadata AS BLOB), CAST(? AS BLOB)) > 0
UNION ALL
SELECT 'step_err', step_payload
FROM steps
WHERE step_type = 17
  AND instr(CAST(step_payload AS BLOB), CAST(? AS BLOB)) > 0;
