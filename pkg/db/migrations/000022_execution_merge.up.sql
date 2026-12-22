ALTER TABLE executions ADD COLUMN merge_base BOOLEAN NOT NULL DEFAULT 0 CHECK (merge_base IN (0, 1));
