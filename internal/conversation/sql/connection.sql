-- macOS confirms a plain sync before the drive stores the data. SQLite copies
-- the log into the database only after a full sync of the log.
PRAGMA checkpoint_fullfsync = ON;
PRAGMA journal_size_limit = 4194304;
