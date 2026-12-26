SELECT id,filename,purpose,mime,bytes,created_at,expires_at
FROM files
WHERE expires_at > :now AND (:purpose='' OR purpose=:purpose)
  AND (:after=0 OR CASE WHEN :asc THEN sequence > :after ELSE sequence < :after END)
ORDER BY CASE WHEN :asc THEN sequence ELSE -sequence END
LIMIT :limit;
