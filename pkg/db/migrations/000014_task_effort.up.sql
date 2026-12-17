ALTER TABLE tasks ADD COLUMN effort TEXT NOT NULL DEFAULT ''
    CHECK (effort IN ('', 'easy', 'medium', 'hard'));
