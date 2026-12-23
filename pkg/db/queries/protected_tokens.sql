-- name: GetProtectedTokens :one
SELECT history FROM protected_tokens WHERE id = 1;

-- name: SaveProtectedTokens :exec
INSERT INTO protected_tokens (id, history) VALUES (1, ?)
ON CONFLICT (id) DO UPDATE SET history = excluded.history;
