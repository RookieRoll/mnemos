-- Action cues are attached to observations, not copied into a second memory
-- store. A retired observation keeps its historical cues but cannot fire.
CREATE TABLE observation_cues (
    observation_id TEXT NOT NULL REFERENCES observations(id) ON DELETE CASCADE,
    cue TEXT NOT NULL CHECK(length(CAST(cue AS BLOB)) BETWEEN 1 AND 1024),
    created_at DATETIME NOT NULL,
    PRIMARY KEY (observation_id, cue)
);

CREATE INDEX idx_observation_cues_cue ON observation_cues(cue);
