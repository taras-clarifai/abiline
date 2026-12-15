-- name: ListPendingLabels :many
WITH status AS (
    SELECT t.id, t.origin_type, t.origin_repository, t.origin_number,
           t.source_repository, t.pull_number, t.label_delivered, t.label_attempted,
           t.label_attempts, t.label_revision,
           CAST(CASE
               WHEN EXISTS (SELECT 1 FROM executions WHERE task_id = t.id AND status IN ('preparing', 'running', 'publishing', 'reconciling'))
                   THEN 'in progress'
               WHEN EXISTS (SELECT 1 FROM executions WHERE task_id = t.id AND status = 'queued')
                   THEN 'assigned'
               ELSE coalesce((
                   SELECT CASE status WHEN 'succeeded' THEN 'finished' ELSE 'failed' END
                   FROM executions WHERE task_id = t.id ORDER BY sequence DESC LIMIT 1
               ), 'assigned')
           END AS TEXT) AS progress
    FROM tasks AS t
    WHERE t.label_pending = 1 AND t.label_after <= sqlc.arg(now)
    ORDER BY t.label_after, t.created_at LIMIT 16
)
SELECT id, origin_type, origin_repository, origin_number, source_repository, pull_number,
       progress, CAST(printf('%s:%s:%d', sqlc.arg(agent_name), progress, coalesce(pull_number, 0)) AS TEXT) AS fingerprint,
       label_delivered, label_attempted, label_attempts, label_revision
FROM status;

-- name: RecordLabelAttempt :execrows
UPDATE tasks SET label_delivered = '', label_attempted = ?, label_attempts = ?, label_after = ?
WHERE id = ? AND label_revision = ?;

-- name: RecordLabelDelivery :exec
UPDATE tasks SET label_delivered = ?, label_attempts = 0, label_after = 0, label_pending = 0
WHERE id = ? AND label_revision = ?;

-- name: ResetLabelsForAgent :exec
UPDATE tasks SET label_pending = 1, label_after = 0
WHERE label_delivered <> '' AND substr(label_delivered, 1, length(sqlc.arg(prefix))) <> sqlc.arg(prefix);
