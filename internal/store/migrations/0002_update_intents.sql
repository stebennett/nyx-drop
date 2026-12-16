ALTER TABLE sites ADD COLUMN content_generation TEXT
    CHECK (content_generation IS NULL OR
           (length(content_generation) = 32 AND content_generation NOT GLOB '*[^0-9a-f]*'));

CREATE TABLE update_intents (
    site_id             TEXT PRIMARY KEY REFERENCES sites(id) ON DELETE RESTRICT,
    operation_id        TEXT NOT NULL UNIQUE
                        CHECK (length(operation_id) = 32 AND operation_id NOT GLOB '*[^0-9a-f]*'),
    expected_generation TEXT
                        CHECK (expected_generation IS NULL OR
                               (length(expected_generation) = 32 AND expected_generation NOT GLOB '*[^0-9a-f]*')),
    phase               TEXT NOT NULL CHECK (phase IN ('prepared', 'committed'))
);
