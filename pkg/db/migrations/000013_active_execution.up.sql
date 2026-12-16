CREATE INDEX executions_active_task ON executions (task_id, sequence DESC)
WHERE status IN ('preparing', 'running', 'publishing', 'reconciling');
