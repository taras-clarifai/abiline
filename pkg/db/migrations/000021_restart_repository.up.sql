ALTER TABLE executions ADD COLUMN restart_repository TEXT NOT NULL DEFAULT '';
ALTER TABLE executions ADD COLUMN restart_base_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE executions ADD COLUMN result_repository TEXT NOT NULL DEFAULT '';

UPDATE executions SET result_repository = (
    SELECT source_repository FROM tasks WHERE tasks.id = executions.task_id
) WHERE comment_state = 'pending';

-- A later restart can change the task's repository before the result is delivered.
CREATE TRIGGER snapshot_result_repository AFTER UPDATE OF comment_state ON executions
WHEN NEW.comment_state = 'pending' AND OLD.comment_state <> 'pending'
BEGIN
    UPDATE executions SET result_repository = CASE
        WHEN NEW.target_type = 'pull_request' THEN NEW.target_repository
        ELSE (SELECT source_repository FROM tasks WHERE id = NEW.task_id)
    END WHERE sequence = NEW.sequence;
END;
