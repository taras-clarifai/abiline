CREATE TABLE control_events (
    target_repository TEXT NOT NULL,
    event_type TEXT NOT NULL,
    event_id TEXT NOT NULL,
    PRIMARY KEY (target_repository, event_type, event_id)
) WITHOUT ROWID;
