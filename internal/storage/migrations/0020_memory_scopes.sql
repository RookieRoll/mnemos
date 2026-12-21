-- Scope B storage split plus explicit global publication grants.
-- observations stays project-only (CHECK scope = 'project'); legacy NULL/"*" rows
-- are unchanged and never auto-promoted. Personal observations live in fully
-- independent tables so legacy entrypoints, snapshots and deletes cannot reach
-- private data. Personal sessions/checkpoints are server-bound to one owner
-- and one domain; global has no session. No existing baseline table is rewritten.
ALTER TABLE observations ADD COLUMN scope TEXT NOT NULL DEFAULT 'project' CHECK (scope = 'project');

CREATE TABLE personal_observations (
    id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL,
    title TEXT NOT NULL,
    content TEXT NOT NULL,
    obs_type TEXT NOT NULL CHECK (obs_type IN (
        'decision','bugfix','pattern','preference','context',
        'architecture','episodic','semantic','procedural',
        'correction','convention','dream'
    )),
    tags TEXT NOT NULL DEFAULT '[]',
    importance INTEGER NOT NULL DEFAULT 5 CHECK (importance BETWEEN 1 AND 10),
    access_count INTEGER NOT NULL DEFAULT 0,
    last_accessed_at DATETIME,
    created_at DATETIME NOT NULL,
    valid_from DATETIME NOT NULL,
    valid_until DATETIME,
    invalidated_at DATETIME,
    expires_at DATETIME,
    content_hash TEXT,
    structured TEXT,
    rationale TEXT,
    embedding BLOB,
    embedding_model TEXT,
    last_exported_at DATETIME,
    source_kind TEXT NOT NULL DEFAULT 'user' CHECK (source_kind IN ('user','tool','agent_inference','dream','import')),
    trust_tier TEXT NOT NULL DEFAULT 'curated' CHECK (trust_tier IN ('raw','curated','skill')),
    derived_from TEXT NOT NULL DEFAULT '[]',
    pinned INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
    topic_key TEXT CHECK (topic_key IS NULL OR length(CAST(topic_key AS BLOB)) <= 256),
    content_hash_normalized TEXT
);

CREATE TABLE personal_observation_evidence (
    observation_id TEXT NOT NULL REFERENCES personal_observations(id) ON DELETE CASCADE,
    evidence_key TEXT NOT NULL,
    locator TEXT NOT NULL,
    relation TEXT NOT NULL CHECK (relation IN ('supports','refutes')),
    revision TEXT NOT NULL DEFAULT '',
    selector TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'unverified' CHECK (status IN ('unverified','matched','changed','unavailable')),
    checked_at TEXT,
    PRIMARY KEY (observation_id, evidence_key)
);

CREATE TABLE personal_observation_cues (
    observation_id TEXT NOT NULL REFERENCES personal_observations(id) ON DELETE CASCADE,
    cue TEXT NOT NULL,
    created_at DATETIME NOT NULL,
    PRIMARY KEY (observation_id, cue)
);

CREATE TABLE personal_observation_links (
    source_id TEXT NOT NULL REFERENCES personal_observations(id) ON DELETE CASCADE,
    target_id TEXT NOT NULL REFERENCES personal_observations(id) ON DELETE CASCADE,
    link_type TEXT NOT NULL CHECK (link_type IN ('related','caused_by','supersedes','contradicts','refines')),
    created_at DATETIME NOT NULL,
    replacement_hash TEXT,
    PRIMARY KEY (source_id, target_id, link_type)
);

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
-- event key have explicit unique indexes (budget listed in evidence).
CREATE TABLE observation_global_grants (
    id TEXT NOT NULL,
    observation_id TEXT NOT NULL,
    source_project TEXT NOT NULL,
    author_id TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    audience_subject TEXT NOT NULL,
    applicable_project TEXT NOT NULL DEFAULT '',
    application_basis TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('pending','approved','rejected','revoked')),
    approval_basis TEXT NOT NULL DEFAULT '',
    approval_payload_hash TEXT NOT NULL DEFAULT '',
    requested_by TEXT NOT NULL,
    approved_by TEXT NOT NULL DEFAULT '',
    valid_until DATETIME NOT NULL,
    revocation_version INTEGER NOT NULL DEFAULT 0 CHECK (revocation_version >= 0),
    event_key TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    approval_event_key TEXT NOT NULL DEFAULT '',
    revoked_by TEXT NOT NULL DEFAULT '',
    revocation_basis TEXT NOT NULL DEFAULT '',
    revocation_event_key TEXT NOT NULL DEFAULT '',
    revocation_payload_hash TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL,
    PRIMARY KEY (audience_subject, applicable_project, observation_id, content_hash)
);
CREATE UNIQUE INDEX idx_global_grants_id ON observation_global_grants(id);
CREATE UNIQUE INDEX idx_global_grants_event ON observation_global_grants(event_key);
