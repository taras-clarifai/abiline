ALTER TABLE tasks DROP COLUMN cleanup;
ALTER TABLE tasks ADD COLUMN tag TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN tag_setup BOOLEAN NOT NULL DEFAULT 0 CHECK (tag_setup IN (0, 1));
ALTER TABLE tasks ADD COLUMN tag_cleanup BOOLEAN NOT NULL DEFAULT 0 CHECK (tag_cleanup IN (0, 1))
    CHECK ((tag <> '') = (tag_setup OR tag_cleanup));
