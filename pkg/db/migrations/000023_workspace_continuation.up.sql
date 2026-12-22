ALTER TABLE tasks ADD COLUMN workspace_secrets BLOB;
ALTER TABLE tasks ADD COLUMN require_clean_checkout BOOLEAN NOT NULL DEFAULT 0 CHECK (require_clean_checkout IN (0, 1));

-- Existing workspaces have no record of past credentials or interrupted shelving.
UPDATE tasks SET require_clean_checkout = 1 WHERE session_id <> '';
