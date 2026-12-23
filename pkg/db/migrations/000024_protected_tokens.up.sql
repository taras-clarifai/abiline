CREATE TABLE protected_tokens (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    history BLOB NOT NULL
);
