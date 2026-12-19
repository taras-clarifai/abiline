-- name: RecordGeneratedComment :exec
INSERT INTO generated_comments (
    host, target_repository, target_type, target_number, comment_id, created_at, body_sha256
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (host, target_repository, target_type, target_number, comment_id)
DO UPDATE SET body_sha256 = excluded.body_sha256;

-- name: GetGeneratedComment :one
SELECT created_at, body_sha256
FROM generated_comments
WHERE host = ? AND target_repository = ? AND target_type = ? AND target_number = ? AND comment_id = ?;
