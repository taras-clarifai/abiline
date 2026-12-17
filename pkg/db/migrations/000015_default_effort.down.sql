ALTER TABLE tasks RENAME COLUMN effort TO old_effort;
ALTER TABLE tasks ADD COLUMN effort TEXT NOT NULL DEFAULT ''
    CHECK (effort IN ('', 'easy', 'medium', 'hard'));
UPDATE tasks SET effort = CASE old_effort WHEN 'default' THEN 'medium' ELSE old_effort END
WHERE old_effort <> '';
ALTER TABLE tasks DROP COLUMN old_effort;
