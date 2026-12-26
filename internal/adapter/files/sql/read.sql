SELECT id,filename,purpose,mime,bytes,created_at,expires_at FROM files
WHERE id=? AND expires_at>?;
