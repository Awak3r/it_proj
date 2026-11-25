-- A row lock, unlike a sequence, orders revisions by transaction commit.
CREATE TABLE IF NOT EXISTS state_revision (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    version bigint NOT NULL DEFAULT 0 CHECK (version >= 0)
);
INSERT INTO state_revision(singleton, version) VALUES (true, 0)
ON CONFLICT (singleton) DO NOTHING;
