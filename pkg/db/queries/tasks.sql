-- name: ReserveTask :execrows
INSERT INTO tasks (
    id, origin_type, origin_repository, origin_number,
    source_repository, base_branch, initial_event_type, initial_event_id, expires_at,
    branch, pull_number, expected_sha, published_sha, submodules, tag, tag_setup, tag_cleanup, effort, keep_open
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT DO NOTHING;

-- name: GetTaskByOrigin :one
SELECT id, origin_type, origin_repository, origin_number, source_repository,
       base_branch, initial_event_type, initial_event_id, created_at, initialized_at,
       lifecycle, expires_at, finalization_reason, setup_environment,
       cleanup_attempts, cleanup_after, cleanup_running, branch, session_id, expected_sha, after_create_state,
       pull_number, published_sha, label_delivered, label_attempted, label_attempts, label_after, hook_in_progress,
       label_pending, label_revision, cleanup_boot_id, cleanup_systemd_invocation, submodules, tag, tag_setup, tag_cleanup, effort, workspace_cleanup,
       workspace_secrets, require_clean_checkout, keep_open
FROM tasks
WHERE origin_repository = ? AND origin_type = ? AND origin_number = ?;

-- name: GetTaskByID :one
SELECT id, origin_type, origin_repository, origin_number, source_repository,
       base_branch, initial_event_type, initial_event_id, created_at, initialized_at,
       lifecycle, expires_at, finalization_reason, setup_environment,
       cleanup_attempts, cleanup_after, cleanup_running, branch, session_id, expected_sha, after_create_state,
       pull_number, published_sha, label_delivered, label_attempted, label_attempts, label_after, hook_in_progress,
       label_pending, label_revision, cleanup_boot_id, cleanup_systemd_invocation, submodules, tag, tag_setup, tag_cleanup, effort, workspace_cleanup,
       workspace_secrets, require_clean_checkout, keep_open
FROM tasks WHERE id = ?;

-- name: GetTaskSession :one
SELECT session_id, lifecycle, expires_at, EXISTS (
    SELECT 1 FROM executions WHERE task_id = tasks.id
    AND status IN ('queued', 'preparing', 'running', 'publishing', 'reconciling')
) AS busy
FROM tasks WHERE tasks.id = ?;

-- name: GetTaskByPull :one
SELECT id, origin_type, origin_repository, origin_number, source_repository,
       base_branch, initial_event_type, initial_event_id, created_at, initialized_at,
       lifecycle, expires_at, finalization_reason, setup_environment,
       cleanup_attempts, cleanup_after, cleanup_running, branch, session_id, expected_sha, after_create_state,
       pull_number, published_sha, label_delivered, label_attempted, label_attempts, label_after, hook_in_progress,
       label_pending, label_revision, cleanup_boot_id, cleanup_systemd_invocation, submodules, tag, tag_setup, tag_cleanup, effort, workspace_cleanup,
       workspace_secrets, require_clean_checkout, keep_open
FROM tasks WHERE source_repository = ? AND pull_number = ?;

-- name: EnableKeepOpen :exec
UPDATE tasks SET keep_open = 1 WHERE id = ? AND origin_type = 'issue';

-- name: EnableSubmodules :exec
UPDATE tasks SET submodules = 1 WHERE id = ? AND origin_type = 'issue';

-- Remember the closure while queued work drains. Replacing the linked branch clears the marker.
-- name: MarkLinkedPullClosed :exec
UPDATE tasks SET finalization_reason = 'pr_closed'
WHERE id = ? AND source_repository = ? AND pull_number = ? AND keep_open AND lifecycle = 'open';

-- Forget the closure when the linked PR is observed open again, so a close-reopen bounce
-- cannot finalize a keep-open task on a stale marker.
-- name: ClearLinkedPullClosed :exec
UPDATE tasks SET finalization_reason = NULL
WHERE id = ? AND source_repository = ? AND pull_number = ? AND keep_open AND lifecycle = 'open' AND finalization_reason = 'pr_closed';

-- Forget the closure when a run is skipped because the workspace has unpublished work,
-- so the latched marker cannot finalize and delete the preserved checkout.
-- name: ClearLinkedPullClosedByID :exec
UPDATE tasks SET finalization_reason = NULL
WHERE id = ? AND keep_open AND lifecycle = 'open' AND finalization_reason = 'pr_closed';

-- name: FinalizeClosedPullIfIdle :exec
UPDATE tasks SET lifecycle = 'finalizing'
WHERE tasks.id = ? AND lifecycle = 'open' AND keep_open AND finalization_reason = 'pr_closed'
AND NOT EXISTS (
    SELECT 1 FROM executions WHERE task_id = tasks.id
    AND status IN ('queued', 'preparing', 'running', 'publishing', 'reconciling')
);

-- name: CompleteInitialization :exec
UPDATE tasks SET initialized_at = unixepoch(), initial_event_type = ?, initial_event_id = ?
WHERE id = ? AND initialized_at IS NULL;

-- name: ReleaseIgnoredReservation :exec
DELETE FROM tasks
WHERE origin_repository = ? AND origin_type = ? AND origin_number = ?
  AND initial_event_type = ? AND initial_event_id = ?
  AND (tasks.id = sqlc.narg(task_id) OR sqlc.narg(task_id) IS NULL)
  AND initialized_at IS NULL AND lifecycle = 'open'
  AND NOT EXISTS (SELECT 1 FROM executions WHERE task_id = tasks.id);

-- name: ListExpiredTasks :many
SELECT id, origin_repository, origin_type, origin_number, source_repository, pull_number
FROM tasks WHERE lifecycle = 'open' AND expires_at <= ?
AND NOT EXISTS (
    SELECT 1 FROM executions WHERE task_id = tasks.id AND status IN ('preparing', 'running', 'publishing', 'reconciling')
)
ORDER BY expires_at, id LIMIT 32;

-- name: RequestFinalization :execrows
UPDATE tasks SET lifecycle = 'finalizing', finalization_reason = coalesce(finalization_reason, sqlc.arg(reason))
WHERE tasks.id = sqlc.arg(id)
AND (sqlc.narg(expired_before) IS NULL OR (
    expires_at <= sqlc.narg(expired_before)
    AND NOT EXISTS (
        SELECT 1 FROM executions WHERE task_id = tasks.id AND status IN ('preparing', 'running', 'publishing', 'reconciling')
    )
))
AND (lifecycle = 'open' OR (
    lifecycle = 'finalizing' AND sqlc.narg(expired_before) IS NULL
    AND EXISTS (SELECT 1 FROM executions WHERE task_id = tasks.id AND status = 'queued')
));

-- name: RequireWorkspaceCleanup :exec
UPDATE tasks SET workspace_cleanup = 1 WHERE id = ?;

-- A claimed execution may have installed the checkout before recording its session.
-- name: FinalizeIdleTask :exec
UPDATE tasks SET lifecycle = 'finalized', setup_environment = NULL, workspace_secrets = NULL, require_clean_checkout = 0
WHERE tasks.id = ? AND tasks.lifecycle = 'finalizing'
AND session_id = '' AND cleanup_running = 0
AND (initialized_at IS NULL OR (NOT workspace_cleanup AND (NOT tag_cleanup OR (tag_setup AND after_create_state = 'pending'))))
AND NOT EXISTS (
    SELECT 1 FROM executions WHERE task_id = tasks.id AND (status <> 'cancelled' OR boot_id <> '')
);

-- name: ListPendingCleanup :many
SELECT id, setup_environment, cleanup_attempts, tag, tag_cleanup, tag_setup, after_create_state, workspace_cleanup, finalization_reason,
       origin_repository, origin_type, origin_number, source_repository, pull_number
FROM tasks
WHERE lifecycle = 'finalizing' AND initialized_at IS NOT NULL AND cleanup_running = 0 AND cleanup_after <= ?
AND NOT EXISTS (
    SELECT 1 FROM executions WHERE task_id = tasks.id AND status IN ('preparing', 'running', 'publishing', 'reconciling')
)
ORDER BY cleanup_after, id LIMIT 8;

-- name: BeginCleanup :execrows
UPDATE tasks SET cleanup_running = 1, cleanup_attempts = cleanup_attempts + 1, cleanup_after = ?,
    cleanup_boot_id = ?, cleanup_systemd_invocation = ?
WHERE id = ? AND lifecycle = 'finalizing' AND cleanup_running = 0;

-- name: RetryCleanup :exec
UPDATE tasks SET cleanup_running = 0, cleanup_boot_id = NULL, cleanup_systemd_invocation = ''
WHERE id = ? AND lifecycle = 'finalizing';

-- name: CompleteCleanup :exec
UPDATE tasks SET setup_environment = NULL, workspace_secrets = NULL, require_clean_checkout = 0,
    cleanup_running = 0, cleanup_boot_id = NULL,
    cleanup_systemd_invocation = '', lifecycle = 'finalized', workspace_cleanup = 0,
    session_id = '', expected_sha = published_sha, after_create_state = 'pending', hook_in_progress = 0
WHERE id = ? AND lifecycle = 'finalizing' AND cleanup_running = 1;

-- A repository switch waits for earlier work, including publication.
-- name: GetNextSourceChange :one
SELECT e.restart_repository, e.restart_base_branch
FROM executions AS e JOIN tasks AS t ON t.id = e.task_id
WHERE e.sequence = (
    SELECT next.sequence FROM executions AS next WHERE next.task_id = ? AND next.status = 'queued' ORDER BY next.sequence LIMIT 1
)
AND t.origin_type = 'issue' AND e.restart_repository <> '' AND e.restart_repository <> t.source_repository
AND NOT EXISTS (
    SELECT 1 FROM executions AS active WHERE active.task_id = t.id
    AND active.status IN ('preparing', 'running', 'publishing', 'reconciling')
);

-- name: RequestRestartCleanup :exec
UPDATE tasks SET lifecycle = 'finalizing', finalization_reason = 'repository_change'
WHERE id = ? AND lifecycle = 'open';

-- name: ApplyRestartSource :exec
UPDATE tasks SET source_repository = ?, base_branch = ?, branch = ?,
    pull_number = NULL, published_sha = '', expected_sha = ''
WHERE id = ? AND lifecycle = 'finalized' AND origin_type = 'issue';

-- name: ResumeQueuedTask :execrows
UPDATE OR IGNORE tasks SET
    lifecycle = CASE WHEN sqlc.narg(finalization_reason) IS NULL THEN 'open' ELSE 'finalizing' END,
    finalization_reason = sqlc.narg(finalization_reason),
    expires_at = sqlc.arg(expires_at), cleanup_attempts = 0, cleanup_after = 0
WHERE tasks.id = sqlc.arg(id) AND lifecycle = 'finalized'
AND EXISTS (SELECT 1 FROM executions WHERE task_id = tasks.id AND status = 'queued');

-- name: RecordWorkspace :exec
UPDATE tasks SET branch = ?, session_id = ?, expected_sha = ? WHERE id = ?;

-- name: ReplaceClosedIssueBranch :execrows
UPDATE tasks SET branch = ?, pull_number = NULL, published_sha = '', expected_sha = '', finalization_reason = NULL
WHERE id = ? AND origin_type = 'issue' AND pull_number = ? AND session_id = '' AND lifecycle = 'open';

-- name: RecordWorkspaceHead :exec
UPDATE tasks SET expected_sha = ? WHERE id = ?;

-- name: RenewExpiry :exec
UPDATE tasks SET expires_at = ? WHERE id = ? AND lifecycle = 'open';

-- name: BeginCreateHook :execrows
UPDATE tasks SET after_create_state = 'running' WHERE id = ? AND after_create_state = 'pending' AND lifecycle = 'open';

-- name: SaveTagEnvironment :exec
UPDATE tasks SET setup_environment = ? WHERE id = ? AND after_create_state = 'running';

-- name: CompleteCreateHook :exec
UPDATE tasks SET after_create_state = 'done' WHERE id = ? AND after_create_state = 'running';

-- name: SetHookInProgress :exec
UPDATE tasks SET hook_in_progress = ? WHERE id = ?;

-- name: SaveWorkspaceSecrets :exec
UPDATE tasks SET workspace_secrets = ? WHERE id = ?;

-- name: SetRequireCleanCheckout :exec
UPDATE tasks SET require_clean_checkout = ? WHERE id = ?;

-- name: RecordPushedHead :exec
UPDATE tasks SET published_sha = sqlc.arg(sha), expected_sha = sqlc.arg(sha) WHERE id = sqlc.arg(id);

-- name: RecordAssociatedPull :exec
UPDATE tasks SET pull_number = ? WHERE id = ?;

-- name: ListUnresolvedReservations :many
SELECT id, origin_repository, origin_type, origin_number, source_repository, pull_number
FROM tasks WHERE initialized_at IS NULL AND lifecycle = 'open' ORDER BY created_at, id;

-- name: ListInterruptedCleanups :many
SELECT id, cleanup_boot_id, cleanup_systemd_invocation,
       origin_repository, origin_type, origin_number, source_repository, pull_number
FROM tasks WHERE cleanup_running = 1 ORDER BY id;
