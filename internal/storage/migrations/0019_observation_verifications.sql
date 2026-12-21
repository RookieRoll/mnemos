-- Append-only cross-Bot verification events. Only two explicit unique
-- B-tree indexes are added: reviewer idempotency/conflict identity and the
-- observation revision lock/latest-decision lookup.
CREATE TABLE observation_verifications (
    id TEXT PRIMARY KEY,
    observation_id TEXT NOT NULL REFERENCES observations(id) ON DELETE CASCADE,
    project TEXT NOT NULL,
    author_id TEXT NOT NULL,
    reviewer_id TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    decision TEXT NOT NULL CHECK (decision IN ('approve', 'reject', 'revoke')),
    reason TEXT NOT NULL DEFAULT '',
    evidence_ref TEXT NOT NULL DEFAULT '',
    event_key TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    created_at DATETIME NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0)
);
CREATE UNIQUE INDEX idx_observation_verifications_event_key ON observation_verifications(project, reviewer_id, event_key);
CREATE UNIQUE INDEX idx_observation_verifications_revision ON observation_verifications(observation_id, revision);
