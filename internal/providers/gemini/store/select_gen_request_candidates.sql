SELECT 'gen' AS kind, data AS blob
FROM gen_metadata
WHERE instr(CAST(data AS TEXT), ?) > 0;
