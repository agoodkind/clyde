SELECT input, output, provider, upstream_id, instructions
FROM responses WHERE id = ? AND expires_at > ?;
