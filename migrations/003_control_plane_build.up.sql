CREATE TABLE IF NOT EXISTS control_plane_build(id INTEGER PRIMARY KEY CHECK(id=1), revision TEXT NOT NULL, recorded_at TEXT NOT NULL);
