CREATE INDEX tasks_pending_labels ON tasks (label_after, created_at) WHERE label_pending = 1;
CREATE INDEX executions_task_sequence ON executions (task_id, sequence DESC);

CREATE TRIGGER mark_labels_on_enqueue AFTER INSERT ON executions
BEGIN
    UPDATE tasks SET label_pending = 1, label_revision = label_revision + 1, label_after = 0 WHERE id = NEW.task_id;
END;

CREATE TRIGGER mark_labels_on_execution_status AFTER UPDATE OF status ON executions
WHEN NEW.status <> OLD.status
BEGIN
    UPDATE tasks SET label_pending = 1, label_revision = label_revision + 1, label_after = 0 WHERE id = NEW.task_id;
END;

CREATE TRIGGER mark_labels_on_pull AFTER UPDATE OF pull_number ON tasks
WHEN NEW.pull_number IS NOT OLD.pull_number
BEGIN
    UPDATE tasks SET label_pending = 1, label_revision = label_revision + 1, label_after = 0 WHERE id = NEW.id;
END;
