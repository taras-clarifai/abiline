UPDATE executions SET status = 'reconciling' WHERE status = 'publishing' AND auto_merge_attempted;
ALTER TABLE executions DROP COLUMN auto_merge_attempted;
