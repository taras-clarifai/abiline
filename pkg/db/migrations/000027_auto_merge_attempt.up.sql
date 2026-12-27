ALTER TABLE executions ADD COLUMN auto_merge_attempted BOOLEAN NOT NULL DEFAULT 0
    CHECK (auto_merge_attempted = 0 OR (auto_merge_attempted = 1 AND auto_merge = 1));

-- A linked request in flight before this migration may already have reached the provider.
UPDATE executions SET auto_merge_attempted = 1
WHERE auto_merge AND status IN ('publishing', 'reconciling') AND publication_write = 'draft'
AND EXISTS (SELECT 1 FROM tasks WHERE id = executions.task_id AND pull_number IS NOT NULL);
