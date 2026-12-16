ALTER TABLE session_access_policies
    ADD COLUMN touch INTEGER NOT NULL DEFAULT 1 CHECK(touch IN (0,1));
