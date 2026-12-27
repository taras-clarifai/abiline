-- name: GetExecutionByEvent :one
SELECT e.id, e.task_id, e.target_type, e.target_number, e.receipt, e.message, e.status, e.comment_state, e.auto_merge,
       t.origin_repository, t.origin_type, t.origin_number, t.source_repository, t.pull_number
FROM executions AS e JOIN tasks AS t ON t.id = e.task_id
WHERE e.target_repository = ? AND e.event_type = ? AND e.event_id = ?;

-- name: CountQueuedExecutions :one
SELECT count(*) FROM executions WHERE status = 'queued';

-- name: CountConcurrentExecutions :one
SELECT count(*) FROM executions WHERE status IN ('preparing', 'running', 'publishing');

-- name: EnqueueExecution :exec
INSERT INTO executions (
    id, task_id, target_repository, target_type, target_number, event_type,
    event_id, reviewed_sha, receipt, message, context, restart_repository, restart_base_branch, merge_base, auto_merge, enable_submodules
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetLatestEncryptedMessage :one
SELECT e.id, e.task_id, e.message, t.origin_repository, t.origin_type, t.origin_number,
       t.source_repository, t.pull_number
FROM executions AS e JOIN tasks AS t ON t.id = e.task_id ORDER BY e.sequence DESC LIMIT 1;

-- name: TaskHasQueuedExecution :one
SELECT EXISTS (
    SELECT 1 FROM executions WHERE task_id = ? AND status = 'queued'
);

-- name: GetTaskExecutionStatus :one
SELECT id, status, created_at, finished_at
FROM executions WHERE sequence = coalesce(
    (SELECT active.sequence FROM executions AS active
     WHERE active.task_id = sqlc.arg(task_id) AND active.status IN ('preparing', 'running', 'publishing', 'reconciling')
       AND (active.event_type <> sqlc.arg(exclude_event) OR sqlc.arg(exclude_event) = '')
     ORDER BY active.sequence DESC LIMIT 1),
    (SELECT latest.sequence FROM executions AS latest
     WHERE latest.task_id = sqlc.arg(task_id)
       AND (latest.event_type <> sqlc.arg(exclude_event) OR sqlc.arg(exclude_event) = '')
     ORDER BY latest.sequence DESC LIMIT 1)
);

-- name: GetPublicationResult :one
SELECT status, candidate_sha, error FROM executions WHERE id = ?;

-- name: GetPreviousExecutionResult :one
SELECT previous.id, previous.status, previous.error, previous.candidate_sha, previous.event_type, previous.merge_base
FROM executions AS current JOIN executions AS previous
  ON previous.task_id = current.task_id AND previous.sequence < current.sequence
WHERE current.id = ?
ORDER BY previous.sequence DESC LIMIT 1;

-- name: RecordControlEvent :execrows
INSERT INTO control_events (target_repository, event_type, event_id)
VALUES (?, ?, ?) ON CONFLICT DO NOTHING;

-- name: CancelQueuedExecutions :exec
UPDATE executions SET status = 'cancelled', finished_at = unixepoch(),
    comment_state = CASE WHEN event_type = 'manual_publish' THEN 'none' ELSE 'pending' END
WHERE task_id = ? AND status = 'queued';

-- name: CancelQueuedRestart :exec
UPDATE executions SET status = 'cancelled', finished_at = unixepoch(), comment_state = 'pending', error = ?
WHERE id = ? AND status = 'queued';

-- name: ListPendingComments :many
SELECT e.id, e.task_id, e.target_repository, e.target_type, e.target_number, e.status, e.comment_attempts, e.comment_started_at,
       e.result, e.error, e.auto_merge, t.origin_repository, t.origin_type, t.origin_number,
       e.result_repository AS source_repository, e.result_pull_number AS pull_number
FROM executions AS e JOIN tasks AS t ON t.id = e.task_id
WHERE e.comment_state = 'pending' AND e.comment_after <= ?
ORDER BY e.comment_after, e.sequence LIMIT 16;

-- name: BeginCommentAttempt :exec
UPDATE executions SET comment_attempts = comment_attempts + 1,
    comment_started_at = coalesce(comment_started_at, sqlc.arg(comment_started_at)), comment_after = sqlc.arg(comment_after)
WHERE id = sqlc.arg(id) AND comment_state = 'pending';

-- name: RecordResultComment :exec
UPDATE executions SET comment_state = 'delivered', comment_id = ?
WHERE id = ?;

-- name: FailResultComment :exec
UPDATE executions SET comment_state = 'failed' WHERE id = ?;

-- name: ClaimExecution :one
UPDATE executions SET status = 'preparing', boot_id = sqlc.arg(boot_id), systemd_invocation = sqlc.arg(systemd_invocation)
WHERE sequence = (
    SELECT next.sequence
    FROM executions AS next JOIN tasks AS task ON task.id = next.task_id
    WHERE next.status = 'queued' AND task.lifecycle = 'open'
    AND (task.expires_at IS NULL OR task.expires_at > unixepoch())
    AND (
        SELECT count(*) FROM executions WHERE status IN ('preparing', 'running', 'publishing')
    ) < sqlc.arg(max_concurrent)
    AND NOT EXISTS (
        SELECT 1
        FROM executions AS active JOIN tasks AS other ON other.id = active.task_id
        WHERE active.status IN ('preparing', 'running', 'publishing', 'reconciling')
        AND other.source_repository = task.source_repository
        AND coalesce(nullif(other.branch, ''), 'agent/' || other.id) =
            coalesce(nullif(task.branch, ''), 'agent/' || task.id)
    )
    ORDER BY next.sequence LIMIT 1
)
RETURNING id, task_id, event_id, target_repository, target_type, target_number;

-- name: GetExecutionByID :one
SELECT e.id, e.task_id, e.target_repository, e.target_type, e.target_number, e.event_type, e.event_id,
       e.reviewed_sha, e.message, e.context, e.status, e.candidate_sha, e.merge_base, e.enable_submodules,
       t.origin_repository, t.origin_type, t.origin_number, t.source_repository, t.pull_number
FROM executions AS e JOIN tasks AS t ON t.id = e.task_id WHERE e.id = ?;

-- name: StartExecution :execrows
UPDATE executions SET status = 'running'
WHERE executions.id = ? AND executions.status = 'preparing'
AND EXISTS (SELECT 1 FROM tasks WHERE id = executions.task_id AND lifecycle = 'open');

-- name: FinishExecution :exec
UPDATE executions SET status = sqlc.arg(status), result = coalesce(sqlc.narg(result), result), error = sqlc.narg(error),
    comment_state = CASE WHEN event_type = 'manual_publish' THEN 'none' ELSE 'pending' END, finished_at = unixepoch(),
     publish_boot_id = NULL, systemd_invocation = ''
WHERE id = sqlc.arg(id) AND status IN ('preparing', 'running', 'publishing', 'reconciling');

-- name: ListInterruptedExecutions :many
SELECT e.id, e.task_id, e.boot_id, e.status, e.publish_boot_id, e.publish_after, e.systemd_invocation,
       t.origin_repository, t.origin_type, t.origin_number, t.source_repository, t.pull_number
FROM executions AS e JOIN tasks AS t ON t.id = e.task_id
WHERE e.status IN ('preparing', 'running', 'publishing', 'reconciling');

-- name: RecordPublicationIntent :execrows
UPDATE executions SET status = 'publishing', candidate_sha = ?, result = ?
WHERE executions.id = ? AND executions.status = 'running'
AND EXISTS (SELECT 1 FROM tasks WHERE id = executions.task_id AND lifecycle = 'open');

-- name: ListPendingPublications :many
SELECT e.id, e.task_id, e.candidate_sha, e.publish_attempts, e.target_repository, e.target_number,
       e.event_type, e.event_id, e.reviewed_sha, e.merge_base, e.auto_merge, e.auto_merge_attempted,
       e.result, e.error, e.status, e.publication_write,
       t.origin_repository, t.origin_type, t.origin_number, t.source_repository, t.pull_number
FROM executions AS e JOIN tasks AS t ON t.id = e.task_id
WHERE e.status IN ('publishing', 'reconciling') AND e.publish_after <= ? AND e.publish_boot_id IS NULL
ORDER BY e.publish_after, e.sequence LIMIT 8;

-- name: BeginPublicationAttempt :exec
UPDATE executions SET publish_attempts = publish_attempts + 1, publish_boot_id = ?, systemd_invocation = ?
WHERE id = ? AND status IN ('publishing', 'reconciling');

-- name: AuthorizePublicationWrite :execrows
UPDATE executions SET publication_write = ?
WHERE executions.id = ? AND executions.status = 'publishing'
AND EXISTS (SELECT 1 FROM tasks WHERE id = executions.task_id AND lifecycle = 'open');

-- Link the new PR before enabling auto-merge so an immediate close event can find the task.
-- name: LinkAutoMergePull :execrows
UPDATE tasks SET pull_number = sqlc.arg(pull_number)
WHERE tasks.id = sqlc.arg(task_id) AND lifecycle = 'open' AND keep_open AND finalization_reason IS NULL
AND (pull_number IS NULL OR pull_number = sqlc.arg(pull_number))
AND EXISTS (
    SELECT 1 FROM executions AS e WHERE e.id = sqlc.arg(execution_id) AND e.task_id = tasks.id
    AND e.status = 'publishing' AND e.auto_merge AND NOT e.auto_merge_attempted
    AND e.publication_write = 'draft' AND e.candidate_sha = tasks.published_sha
);

-- name: BeginAutoMerge :execrows
UPDATE executions SET auto_merge_attempted = 1
WHERE executions.id = sqlc.arg(execution_id) AND status = 'publishing' AND auto_merge AND NOT auto_merge_attempted
AND publication_write = 'draft' AND EXISTS (
    SELECT 1 FROM tasks AS t WHERE t.id = executions.task_id AND t.lifecycle = 'open' AND t.keep_open
    AND t.finalization_reason IS NULL AND t.pull_number = sqlc.arg(pull_number) AND t.published_sha = executions.candidate_sha
);

-- name: AllowAutoMergeRetry :execrows
UPDATE executions SET auto_merge_attempted = 0
WHERE id = ? AND status = 'publishing' AND auto_merge_attempted;

-- name: StartPublicationReconciliation :execrows
UPDATE executions SET status = 'reconciling', publish_attempts = 1, error = sqlc.narg(error)
WHERE id = sqlc.arg(id) AND status = 'publishing';

-- name: RetryPublication :exec
UPDATE executions SET publish_boot_id = NULL, systemd_invocation = '', publish_after = ?
WHERE id = ? AND status IN ('publishing', 'reconciling');
