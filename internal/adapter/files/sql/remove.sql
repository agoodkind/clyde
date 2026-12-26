DELETE FROM files
WHERE id=?1 OR (?1='' AND expires_at<=?2)
RETURNING id,expires_at;
