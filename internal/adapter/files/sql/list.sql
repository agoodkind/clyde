SELECT id,filename,purpose,mime,bytes,created_at,expires_at
FROM files
WHERE expires_at > :now AND (:purpose='' OR purpose=:purpose)
  AND (:after='' OR CASE WHEN :asc THEN sequence > (SELECT sequence FROM files WHERE id=:after)
                    ELSE sequence < (SELECT sequence FROM files WHERE id=:after) END)
ORDER BY CASE WHEN :asc THEN sequence ELSE -sequence END
LIMIT :limit;
