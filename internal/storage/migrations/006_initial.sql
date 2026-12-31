ALTER TABLE system_preferences ADD COLUMN clipboard_sync INTEGER NOT NULL DEFAULT 0 CHECK(clipboard_sync IN (0,1));
