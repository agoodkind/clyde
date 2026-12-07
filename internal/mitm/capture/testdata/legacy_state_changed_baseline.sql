UPDATE baselines
SET snapshot = '{"upstream":{"name":"changed"},"flavors":[]}', updated_at = 1800000000000000000
WHERE upstream = 'claude-code';
