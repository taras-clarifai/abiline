CREATE TABLE generated_comments (
    host TEXT NOT NULL,
    target_repository TEXT NOT NULL,
    target_type TEXT NOT NULL,
    target_number INTEGER NOT NULL,
    comment_id INTEGER NOT NULL CHECK (comment_id > 0),
    created_at INTEGER NOT NULL,
    body_sha256 BLOB NOT NULL CHECK (length(body_sha256) = 32),
    PRIMARY KEY (host, target_repository, target_type, target_number, comment_id)
) WITHOUT ROWID;
