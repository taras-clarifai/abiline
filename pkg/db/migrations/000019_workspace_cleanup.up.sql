ALTER TABLE tasks ADD COLUMN workspace_cleanup BOOLEAN NOT NULL DEFAULT 0 CHECK (workspace_cleanup IN (0, 1));
