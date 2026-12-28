CREATE TABLE changes (entry TEXT NOT NULL);
CREATE TRIGGER records_inserted AFTER INSERT ON records BEGIN
	INSERT INTO changes VALUES ('insert record ' || new.conversation_id);
END;
CREATE TRIGGER records_updated AFTER UPDATE ON records BEGIN
	INSERT INTO changes VALUES ('update record ' || new.conversation_id);
END;
CREATE TRIGGER records_deleted AFTER DELETE ON records BEGIN
	INSERT INTO changes VALUES ('delete record ' || old.conversation_id);
END;
CREATE TRIGGER stamps_inserted AFTER INSERT ON stamps BEGIN
	INSERT INTO changes VALUES ('insert stamp ' || new.artifact_path);
END;
CREATE TRIGGER stamps_updated AFTER UPDATE ON stamps BEGIN
	INSERT INTO changes VALUES ('update stamp ' || new.artifact_path);
END;
CREATE TRIGGER stamps_deleted AFTER DELETE ON stamps BEGIN
	INSERT INTO changes VALUES ('delete stamp ' || old.artifact_path);
END;
CREATE TRIGGER scan_states_updated AFTER UPDATE ON scan_states BEGIN
	INSERT INTO changes VALUES ('update scan state ' || new.artifact_path);
END;
CREATE TRIGGER refresh_updated AFTER UPDATE ON refresh BEGIN
	INSERT INTO changes VALUES ('update refresh');
END;
