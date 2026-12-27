ALTER TABLE executions ADD COLUMN enable_submodules BOOLEAN NOT NULL DEFAULT 0
    CHECK (enable_submodules = 0 OR (enable_submodules = 1 AND event_type = 'issue_run'));
