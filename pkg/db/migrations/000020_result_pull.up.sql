ALTER TABLE executions ADD COLUMN result_pull_number INTEGER;

UPDATE executions SET result_pull_number = (
    SELECT pull_number FROM tasks WHERE tasks.id = executions.task_id
) WHERE comment_state = 'pending';

CREATE TRIGGER snapshot_result_pull AFTER UPDATE OF comment_state ON executions
WHEN NEW.comment_state = 'pending' AND OLD.comment_state <> 'pending'
BEGIN
    UPDATE executions SET result_pull_number = CASE
        WHEN NEW.target_type = 'pull_request' THEN NEW.target_number
        ELSE (SELECT pull_number FROM tasks WHERE id = NEW.task_id)
    END WHERE sequence = NEW.sequence;
END;
