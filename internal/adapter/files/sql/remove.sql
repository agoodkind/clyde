DELETE FROM files WHERE id=? OR expires_at<=? RETURNING id,expires_at;
