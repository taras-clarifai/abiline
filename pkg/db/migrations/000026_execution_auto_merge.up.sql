ALTER TABLE executions ADD COLUMN auto_merge BOOLEAN NOT NULL DEFAULT 0
    CHECK (auto_merge = 0 OR (auto_merge = 1 AND event_type = 'issue_run'));
