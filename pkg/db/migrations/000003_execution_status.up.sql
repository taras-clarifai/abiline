CREATE INDEX executions_status_sequence ON executions (status, sequence);
CREATE INDEX executions_task_status ON executions (task_id, status);
