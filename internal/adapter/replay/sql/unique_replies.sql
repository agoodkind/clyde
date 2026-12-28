SELECT conversation_id, min(reply_id)
FROM replies
WHERE conversation_id IN (SELECT value FROM json_each(?))
GROUP BY conversation_id
HAVING count(*) = 1;
