-- Incremental PostgreSQL migration for cross-Bot verification events.
-- No baseline file rewrite and no trgm/GIN index changes. Only two explicit
-- unique B-tree indexes exist on observation_verifications (id is NOT NULL
-- without PRIMARY KEY, so there is no implicit PK index). No FK to
-- observations: reject/revoke history survives delete/recreate/import.
CREATE TABLE observation_verifications (
    id TEXT NOT NULL,
    observation_id TEXT NOT NULL,
    project TEXT NOT NULL,
    author_id TEXT NOT NULL,
    reviewer_id TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    decision TEXT NOT NULL CHECK (decision IN ('approve', 'reject', 'revoke')),
    reason TEXT NOT NULL DEFAULT '',
    evidence_ref TEXT NOT NULL DEFAULT '',
    event_key TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    trusted INTEGER NOT NULL DEFAULT 0 CHECK (trusted IN (0, 1)),
    created_at TIMESTAMPTZ NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0)
);
CREATE UNIQUE INDEX idx_observation_verifications_event_key ON observation_verifications(project, reviewer_id, event_key);
CREATE UNIQUE INDEX idx_observation_verifications_revision ON observation_verifications(observation_id, revision);

-- Trusted switch basis for phased legacy sharing; no indexes and never
-- imported from snapshots. Deleting an observation cascades only this marker.
CREATE TABLE observation_verification_legacy (
    observation_id TEXT REFERENCES observations(id) ON DELETE CASCADE,
    project TEXT NOT NULL,
    author_id TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    captured_at TIMESTAMPTZ NOT NULL
);
INSERT INTO observation_verification_legacy(observation_id, project, author_id, content_hash, captured_at)
SELECT id, COALESCE(project, ''), agent_id, COALESCE(content_hash, ''), CURRENT_TIMESTAMP
FROM observations
WHERE source_kind = 'user' AND trust_tier = 'curated'
  AND obs_type IN ('decision', 'bugfix', 'pattern', 'architecture', 'correction', 'convention', 'semantic', 'procedural');
