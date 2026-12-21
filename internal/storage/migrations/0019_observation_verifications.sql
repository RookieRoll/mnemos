-- Append-only cross-Bot verification events. Only two explicit unique
-- B-tree indexes exist on this table: id is NOT NULL without PRIMARY KEY so
-- SQLite/PG add no implicit third index. Events deliberately have no FK to
-- observations: deleting/recreating or importing an observation must not
-- erase reject/revoke history.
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
    created_at DATETIME NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0)
);
CREATE UNIQUE INDEX idx_observation_verifications_event_key ON observation_verifications(project, reviewer_id, event_key);
CREATE UNIQUE INDEX idx_observation_verifications_revision ON observation_verifications(observation_id, revision);

-- Trusted switch basis for phased re-review of legacy compliant shares under
-- require_for_new_sharing. The migration captures pre-0019 user+curated rows;
-- thereafter non-strict saves record their row here server-side. Snapshots
-- never import these grants, and deleting an observation removes only this
-- eligibility marker (cascade), never verification history. No indexes.
CREATE TABLE observation_verification_legacy (
    observation_id TEXT REFERENCES observations(id) ON DELETE CASCADE,
    project TEXT NOT NULL,
    author_id TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    captured_at DATETIME NOT NULL
);
INSERT INTO observation_verification_legacy(observation_id, project, author_id, content_hash, captured_at)
SELECT id, COALESCE(project, ''), agent_id, COALESCE(content_hash, ''), CURRENT_TIMESTAMP
FROM observations
WHERE source_kind = 'user' AND trust_tier = 'curated'
  AND obs_type IN ('decision', 'bugfix', 'pattern', 'architecture', 'correction', 'convention', 'semantic', 'procedural');
