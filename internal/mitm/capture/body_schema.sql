-- Each request repeats the earlier messages of its conversation. These tables
-- store each different piece of a body once. The bodies view returns the
-- original bytes under the names of the columns that the bodies table had.
CREATE TABLE IF NOT EXISTS body_pieces (
	piece_id INTEGER PRIMARY KEY,
	content BLOB NOT NULL
);
-- The writer reads the digests once when it opens the file. An index on the
-- digest would change a different page for each new piece.
CREATE TABLE IF NOT EXISTS body_digests (
	piece_id INTEGER PRIMARY KEY,
	digest BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS body_facts (
	request_row_id INTEGER NOT NULL,
	which TEXT NOT NULL,
	content_type TEXT NOT NULL DEFAULT '',
	is_text INTEGER NOT NULL DEFAULT 0,
	truncated INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (request_row_id, which)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS body_parts (
	request_row_id INTEGER NOT NULL,
	which TEXT NOT NULL,
	position INTEGER NOT NULL,
	piece_id INTEGER NOT NULL,
	PRIMARY KEY (request_row_id, which, position)
) WITHOUT ROWID;
CREATE VIEW IF NOT EXISTS bodies AS
SELECT
	facts.request_row_id AS request_row_id,
	facts.which AS which,
	facts.content_type AS content_type,
	facts.is_text AS is_text,
	facts.truncated AS truncated,
	(
		SELECT CAST(group_concat(ordered.content, '') AS BLOB)
		FROM (
			SELECT pieces.content AS content
			FROM body_parts AS parts
			JOIN body_pieces AS pieces ON pieces.piece_id = parts.piece_id
			WHERE parts.request_row_id = facts.request_row_id AND parts.which = facts.which
			ORDER BY parts.position
		) AS ordered
	) AS data
FROM body_facts AS facts;
-- An earlier Clyde version and the legacy import insert whole bodies. The
-- trigger stores such a body as one piece.
CREATE TRIGGER IF NOT EXISTS bodies_insert INSTEAD OF INSERT ON bodies
BEGIN
	INSERT INTO body_facts (request_row_id, which, content_type, is_text, truncated)
	VALUES (
		new.request_row_id,
		new.which,
		coalesce(new.content_type, ''),
		coalesce(new.is_text, 0),
		coalesce(new.truncated, 0)
	);
	INSERT INTO body_pieces (content) SELECT new.data WHERE new.data IS NOT NULL;
	INSERT INTO body_parts (request_row_id, which, position, piece_id)
	SELECT new.request_row_id, new.which, 0, last_insert_rowid() WHERE new.data IS NOT NULL;
END;
