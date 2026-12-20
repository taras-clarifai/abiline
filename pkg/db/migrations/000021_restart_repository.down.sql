DROP TRIGGER snapshot_result_repository;
ALTER TABLE executions DROP COLUMN result_repository;
ALTER TABLE executions DROP COLUMN restart_base_branch;
ALTER TABLE executions DROP COLUMN restart_repository;
