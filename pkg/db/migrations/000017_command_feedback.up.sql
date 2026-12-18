CREATE TABLE command_feedback (
    target_repository TEXT NOT NULL,
    event_type TEXT NOT NULL,
    event_id TEXT NOT NULL,
    target_type TEXT NOT NULL,
    target_number INTEGER NOT NULL,
    review_id TEXT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('skipped', 'accepted', 'working', 'status')),
    detail TEXT NOT NULL,
    eyes BOOLEAN NOT NULL DEFAULT FALSE,
    sleeping BOOLEAN NOT NULL DEFAULT FALSE,
    reply_outcome TEXT NOT NULL DEFAULT '',
    reply_id INTEGER NOT NULL DEFAULT 0,
    attempts INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL DEFAULT (unixepoch()),
    retry_after INTEGER NOT NULL DEFAULT (unixepoch()),
    PRIMARY KEY (target_repository, event_type, event_id)
) WITHOUT ROWID;

CREATE INDEX command_feedback_pending ON command_feedback(retry_after) WHERE retry_after > 0;
