-- Scope B: project/personal observation scope plus explicit global publication grants.
-- Existing observations default to project; legacy NULL/"*" rows are unchanged and
-- never auto-promoted. Personal sessions/checkpoints are server-bound to one owner
-- and one domain; global has no session. No existing baseline table is rewritten.
ALTER TABLE observations ADD COLUMN scope TEXT NOT NULL DEFAULT 'project' CHECK (scope IN ('project','personal'));

CREATE TABLE personal_sessions (
    id TEXT PRIMARY KEY,
    owner_id TEXT NOT NULL,
    goal TEXT,
    summary TEXT,
    reflection TEXT,
    status TEXT NOT NULL DEFAULT 'ok' CHECK (status IN ('ok','failed','blocked','abandoned')),
    outcome_tags TEXT NOT NULL DEFAULT '[]',
    started_at DATETIME NOT NULL,
    ended_at DATETIME
);

CREATE TABLE personal_checkpoints (
    session_id TEXT PRIMARY KEY REFERENCES personal_sessions(id) ON DELETE CASCADE,
    owner_id TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    payload TEXT CHECK (payload IS NULL OR length(CAST(payload AS BLOB)) <= 16384),
    visibility TEXT NOT NULL CHECK (visibility = 'owner'),
    updated_at DATETIME NOT NULL,
    last_request_id TEXT NOT NULL,
    last_request_hash TEXT NOT NULL
);

-- Explicit global publication grant: one lifecycle row per source observation,
-- content version, audience subject and applicable project (empty = no-project
-- audience). The composite primary key is the lookup index for readers; id and
-- idempotency key have explicit unique indexes (budget listed in evidence).
CREATE TABLE observation_global_grants (
    id TEXT NOT NULL,
    observation_id TEXT NOT NULL,
    source_project TEXT NOT NULL,
    author_id TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    audience_subject TEXT NOT NULL,
    applicable_project TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('pending','approved','rejected','revoked')),
    approval_basis TEXT NOT NULL DEFAULT '',
    requested_by TEXT NOT NULL,
    approved_by TEXT NOT NULL DEFAULT '',
    valid_until DATETIME NOT NULL,
    revocation_version INTEGER NOT NULL DEFAULT 0 CHECK (revocation_version >= 0),
    event_key TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    approval_event_key TEXT NOT NULL DEFAULT '',
    revocation_event_key TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL,
    PRIMARY KEY (audience_subject, applicable_project, observation_id, content_hash)
);
CREATE UNIQUE INDEX idx_global_grants_id ON observation_global_grants(id);
CREATE UNIQUE INDEX idx_global_grants_event ON observation_global_grants(requested_by, event_key);
