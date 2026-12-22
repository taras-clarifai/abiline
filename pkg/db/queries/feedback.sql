-- name: QueueCommandFeedback :exec
INSERT INTO command_feedback (
    target_repository, event_type, event_id, target_type, target_number, review_id, outcome, detail
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (target_repository, event_type, event_id) DO UPDATE SET
    outcome = excluded.outcome, detail = excluded.detail, retry_after = unixepoch(),
    attempts = CASE WHEN excluded.outcome = 'status' THEN 0 ELSE command_feedback.attempts END,
    eyes = CASE WHEN excluded.outcome = 'status' THEN FALSE ELSE command_feedback.eyes END
WHERE (command_feedback.outcome = 'skipped' AND excluded.outcome != 'skipped')
   OR (command_feedback.outcome = 'status' AND excluded.outcome = 'status');

-- name: GetCommandFeedback :one
SELECT target_repository, event_type, event_id, target_type, target_number, review_id,
       outcome, detail, eyes, sleeping, reply_outcome, reply_id, attempts, created_at, retry_after
FROM command_feedback
WHERE target_repository = ? AND event_type = ? AND event_id = ?;

-- name: ListPendingCommandFeedback :many
SELECT target_repository, event_type, event_id FROM command_feedback
WHERE retry_after > 0 AND retry_after <= ?
ORDER BY retry_after LIMIT 16;

-- name: BeginFeedbackReply :exec
UPDATE command_feedback SET reply_outcome = outcome
WHERE target_repository = ? AND event_type = ? AND event_id = ?;

-- name: SaveCommandFeedback :exec
UPDATE command_feedback SET detail = ?, eyes = ?, sleeping = ?, reply_outcome = ?, reply_id = ?, attempts = attempts + 1, retry_after = ?
WHERE target_repository = ? AND event_type = ? AND event_id = ?;
