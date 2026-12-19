-- Mnemos PostgreSQL baseline equivalent to SQLite migrations 0001..0018.
-- PostgreSQL 16 baseline: TIMESTAMPTZ, JSONB, BYTEA vectors, tsvector + GIN.

CREATE TABLE sessions (
    id              TEXT PRIMARY KEY,
    agent_id        TEXT NOT NULL DEFAULT 'default',
    project         TEXT,
    goal            TEXT,
    summary         TEXT,
    reflection      TEXT,
    status          TEXT NOT NULL DEFAULT 'ok' CHECK (status IN ('ok','failed','blocked','abandoned')),
    outcome_tags    JSONB NOT NULL DEFAULT '[]'::jsonb,
    started_at      TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    ended_at        TIMESTAMPTZ,
    host_session_id TEXT
);
CREATE INDEX idx_sessions_agent   ON sessions(agent_id);
CREATE INDEX idx_sessions_project ON sessions(project);
CREATE INDEX idx_sessions_started ON sessions(started_at DESC);
CREATE INDEX idx_sessions_status  ON sessions(status);
CREATE INDEX idx_sessions_host ON sessions(host_session_id) WHERE host_session_id IS NOT NULL;

CREATE TABLE observations (
    id                      TEXT PRIMARY KEY,
    session_id              TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    agent_id                TEXT NOT NULL DEFAULT 'default',
    project                 TEXT,
    title                   TEXT NOT NULL,
    content                 TEXT NOT NULL,
    obs_type                TEXT NOT NULL CHECK (obs_type IN (
        'decision','bugfix','pattern','preference','context',
        'architecture','episodic','semantic','procedural',
        'correction','convention','dream'
    )),
    tags                    JSONB NOT NULL DEFAULT '[]'::jsonb,
    importance              INTEGER NOT NULL DEFAULT 5 CHECK (importance BETWEEN 1 AND 10),
    access_count            INTEGER NOT NULL DEFAULT 0,
    last_accessed_at        TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    valid_from              TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    valid_until             TIMESTAMPTZ,
    invalidated_at          TIMESTAMPTZ,
    expires_at              TIMESTAMPTZ,
    content_hash            TEXT,
    structured              TEXT,
    rationale               TEXT,
    embedding               BYTEA,
    embedding_model         TEXT,
    last_exported_at        TIMESTAMPTZ,
    source_kind             TEXT NOT NULL DEFAULT 'user' CHECK (source_kind IN ('user','tool','agent_inference','dream','import')),
    trust_tier              TEXT NOT NULL DEFAULT 'curated' CHECK (trust_tier IN ('raw','curated','skill')),
    derived_from            JSONB NOT NULL DEFAULT '[]'::jsonb,
    pinned                  SMALLINT NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
    topic_key               TEXT CHECK (topic_key IS NULL OR octet_length(topic_key) <= 256),
    content_hash_normalized TEXT,
    search_vector           tsvector GENERATED ALWAYS AS (
        to_tsvector('simple', coalesce(title,'') || ' ' || coalesce(content,'') || ' ' || coalesce(tags::text,''))
    ) STORED
);
CREATE INDEX idx_obs_agent_project  ON observations(agent_id, project);
CREATE INDEX idx_obs_session        ON observations(session_id);
CREATE INDEX idx_obs_type           ON observations(obs_type);
CREATE INDEX idx_obs_created        ON observations(created_at DESC);
CREATE INDEX idx_obs_valid_until    ON observations(valid_until);
CREATE INDEX idx_obs_invalidated    ON observations(invalidated_at);
CREATE INDEX idx_obs_expires        ON observations(expires_at);
CREATE INDEX idx_obs_content_hash   ON observations(agent_id, project, content_hash);
CREATE INDEX idx_obs_exported       ON observations(last_exported_at);
CREATE INDEX idx_obs_trust_tier     ON observations(trust_tier);
CREATE INDEX idx_obs_source_kind    ON observations(source_kind);
CREATE INDEX idx_obs_pinned         ON observations(pinned);
CREATE INDEX idx_obs_topic          ON observations(agent_id, project, topic_key);
CREATE INDEX idx_obs_agent_project_normalized ON observations(agent_id, project, content_hash_normalized);
CREATE INDEX idx_obs_session_title  ON observations(session_id, title, created_at);
CREATE INDEX idx_obs_search_vector  ON observations USING gin(search_vector);

CREATE TABLE observation_evidence (
    observation_id TEXT NOT NULL REFERENCES observations(id) ON DELETE CASCADE,
    evidence_key   TEXT NOT NULL CHECK (char_length(evidence_key) = 64 AND evidence_key ~ '^[0-9a-f]{64}$'),
    locator        TEXT NOT NULL CHECK (octet_length(locator) BETWEEN 1 AND 2048),
    relation       TEXT NOT NULL CHECK (relation IN ('supports','refutes')),
    revision       TEXT NOT NULL DEFAULT '' CHECK (octet_length(revision) <= 256),
    selector       TEXT NOT NULL DEFAULT '' CHECK (octet_length(selector) <= 512),
    fingerprint    TEXT NOT NULL DEFAULT '' CHECK (fingerprint = '' OR (char_length(fingerprint) = 64 AND fingerprint ~ '^[0-9a-f]{64}$')),
    status         TEXT NOT NULL DEFAULT 'unverified' CHECK (status IN ('unverified','matched','changed','unavailable')),
    checked_at     TEXT,
    PRIMARY KEY (observation_id, evidence_key)
);

CREATE FUNCTION observation_evidence_bound() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM observation_evidence WHERE observation_id = NEW.observation_id AND evidence_key = NEW.evidence_key)
       AND (SELECT count(*) FROM observation_evidence WHERE observation_id = NEW.observation_id) >= 16 THEN
        RAISE EXCEPTION 'evidence reference limit exceeded';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER observation_evidence_bound BEFORE INSERT ON observation_evidence
FOR EACH ROW EXECUTE FUNCTION observation_evidence_bound();

CREATE TABLE observation_links (
    source_id        TEXT NOT NULL REFERENCES observations(id) ON DELETE CASCADE,
    target_id        TEXT NOT NULL REFERENCES observations(id) ON DELETE CASCADE,
    link_type        TEXT NOT NULL CHECK (link_type IN ('related','caused_by','supersedes','contradicts','refines')),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    replacement_hash TEXT,
    PRIMARY KEY (source_id, target_id, link_type)
);
CREATE INDEX idx_links_target ON observation_links(target_id);

CREATE TABLE observation_near_dups (
    survivor_id      TEXT NOT NULL REFERENCES observations(id) ON DELETE CASCADE,
    incoming_content TEXT NOT NULL,
    incoming_hash    TEXT NOT NULL,
    normalized_hash  TEXT NOT NULL,
    reason           TEXT NOT NULL CHECK (reason IN ('content_hash', 'session_title')),
    agent_id         TEXT NOT NULL,
    project          TEXT,
    session_id       TEXT,
    title            TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_near_dups_survivor ON observation_near_dups(survivor_id);

CREATE TABLE observation_cues (
    observation_id TEXT NOT NULL REFERENCES observations(id) ON DELETE CASCADE,
    cue            TEXT NOT NULL CHECK (octet_length(cue) BETWEEN 1 AND 1024),
    created_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (observation_id, cue)
);
CREATE INDEX idx_observation_cues_cue ON observation_cues(cue);

CREATE TABLE skills (
    id              TEXT PRIMARY KEY,
    agent_id        TEXT NOT NULL DEFAULT 'default',
    name            TEXT NOT NULL,
    description     TEXT NOT NULL,
    procedure       TEXT NOT NULL,
    pitfalls        TEXT,
    tags            JSONB NOT NULL DEFAULT '[]'::jsonb,
    source_sessions JSONB NOT NULL DEFAULT '[]'::jsonb,
    use_count       INTEGER NOT NULL DEFAULT 0,
    success_count   INTEGER NOT NULL DEFAULT 0,
    effectiveness   DOUBLE PRECISION NOT NULL DEFAULT 0.0 CHECK (effectiveness BETWEEN 0.0 AND 1.0),
    version         INTEGER NOT NULL DEFAULT 1,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_exported_at TIMESTAMPTZ,
    UNIQUE(agent_id, name),
    search_vector   tsvector GENERATED ALWAYS AS (
        to_tsvector('simple', coalesce(name,'') || ' ' || coalesce(description,'') || ' ' || coalesce(procedure,'') || ' ' || coalesce(tags::text,''))
    ) STORED
);
CREATE INDEX idx_skills_agent ON skills(agent_id);
CREATE INDEX idx_skills_name  ON skills(name);
CREATE INDEX idx_skills_search_vector ON skills USING gin(search_vector);

CREATE TABLE file_touches (
    project    TEXT NOT NULL,
    agent_id   TEXT NOT NULL DEFAULT 'default',
    path       TEXT NOT NULL,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    note       TEXT,
    touched_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE NULLS NOT DISTINCT (project, agent_id, path, session_id, touched_at)
);
CREATE INDEX idx_touches_path    ON file_touches(project, agent_id, path);
CREATE INDEX idx_touches_recency ON file_touches(touched_at DESC);

CREATE TABLE rumination_candidates (
    id                TEXT PRIMARY KEY,
    monitor_name      TEXT NOT NULL,
    severity          INTEGER NOT NULL CHECK (severity BETWEEN 1 AND 3),
    reason            TEXT NOT NULL,
    target_kind       TEXT NOT NULL CHECK (target_kind IN ('skill','observation')),
    target_id         TEXT NOT NULL,
    evidence          JSONB NOT NULL DEFAULT '[]'::jsonb,
    status            TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','resolved','dismissed')),
    resolved_by       TEXT,
    resolved_at       TIMESTAMPTZ,
    dismissed_reason  TEXT,
    dismissed_at      TIMESTAMPTZ,
    detected_at       TIMESTAMPTZ NOT NULL,
    updated_at        TIMESTAMPTZ NOT NULL
);
CREATE UNIQUE INDEX idx_rumination_dedup ON rumination_candidates(monitor_name, target_kind, target_id);
CREATE INDEX idx_rumination_pending ON rumination_candidates(status, severity DESC, detected_at DESC);
CREATE INDEX idx_rumination_target ON rumination_candidates(target_kind, target_id);

CREATE TABLE injections (
    id         TEXT PRIMARY KEY,
    kind       TEXT NOT NULL,
    ref_id     TEXT NOT NULL,
    channel    TEXT NOT NULL,
    agent_id   TEXT NOT NULL DEFAULT '',
    project    TEXT,
    session_id TEXT,
    created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX idx_injections_ref ON injections(kind, ref_id, created_at DESC);
CREATE INDEX idx_injections_session ON injections(session_id) WHERE session_id IS NOT NULL;

CREATE TABLE session_continuity_bindings (
    session_id         TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    agent_id           TEXT NOT NULL,
    workspace_key      TEXT NOT NULL,
    workspace_root     TEXT NOT NULL,
    harness_kind       TEXT NOT NULL,
    host_session_id    TEXT NOT NULL DEFAULT '',
    start_key          TEXT NOT NULL,
    start_request_hash TEXT NOT NULL,
    UNIQUE(agent_id, workspace_key, harness_kind, start_key)
);
CREATE INDEX idx_continuity_workspace ON session_continuity_bindings(workspace_key, agent_id);

CREATE TABLE session_checkpoints (
    session_id        TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    revision          INTEGER NOT NULL CHECK (revision > 0),
    payload           JSONB CHECK (payload IS NULL OR octet_length(payload::text) <= 16384),
    visibility        TEXT NOT NULL CHECK (visibility IN ('owner','workspace')),
    updated_at        TIMESTAMPTZ NOT NULL,
    last_request_id   TEXT NOT NULL,
    last_request_hash TEXT NOT NULL
);

CREATE TABLE maintenance_coordinator (
    singleton     INTEGER PRIMARY KEY CHECK (singleton = 1),
    last_success  DOUBLE PRECISION,
    owner_token   TEXT,
    lease_until   DOUBLE PRECISION,
    cycle_id      TEXT,
    decay_applied BOOLEAN NOT NULL DEFAULT false,
    CHECK ((owner_token IS NULL) = (lease_until IS NULL)),
    CHECK (cycle_id IS NOT NULL OR decay_applied = false)
);
INSERT INTO maintenance_coordinator(singleton, decay_applied) VALUES (1, false);

CREATE TABLE native_docs (
    id          TEXT PRIMARY KEY,
    root        TEXT NOT NULL,
    path        TEXT NOT NULL,
    project     TEXT NOT NULL,
    name        TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    doc_type    TEXT NOT NULL DEFAULT '',
    body        TEXT NOT NULL,
    size        INTEGER NOT NULL CHECK (size >= 0),
    modified_at TIMESTAMPTZ NOT NULL,
    indexed_at  TIMESTAMPTZ NOT NULL,
    UNIQUE(root, path),
    search_vector tsvector GENERATED ALWAYS AS (
        to_tsvector('simple', coalesce(name,'') || ' ' || coalesce(description,'') || ' ' || coalesce(body,''))
    ) STORED
);
CREATE INDEX idx_native_docs_scope ON native_docs(root, project);
CREATE INDEX idx_native_docs_search_vector ON native_docs USING gin(search_vector);

CREATE TABLE delivery_events (
    id              TEXT PRIMARY KEY,
    created_at      TIMESTAMPTZ NOT NULL,
    channel         TEXT NOT NULL,
    host_session_id TEXT,
    session_id      TEXT,
    agent_id        TEXT NOT NULL DEFAULT '',
    project         TEXT,
    arm             TEXT CHECK (arm IS NULL OR arm IN ('push', 'index')),
    policy_version  TEXT NOT NULL DEFAULT '',
    candidate_count INTEGER NOT NULL DEFAULT 0 CHECK (candidate_count >= 0),
    candidate_ids   JSONB NOT NULL DEFAULT '[]'::jsonb,
    displayed_ids   JSONB NOT NULL DEFAULT '[]'::jsonb,
    host_confirmed  SMALLINT NOT NULL DEFAULT 0 CHECK (host_confirmed IN (0, 1)),
    chars           INTEGER NOT NULL DEFAULT 0 CHECK (chars >= 0),
    selected_ids    JSONB NOT NULL DEFAULT '[]'::jsonb
);
CREATE INDEX idx_delivery_events_host ON delivery_events(host_session_id, created_at) WHERE host_session_id IS NOT NULL;
CREATE INDEX idx_delivery_events_time ON delivery_events(created_at);

CREATE TABLE experiment_assignments (
    harness_kind       TEXT NOT NULL,
    host_session_id    TEXT NOT NULL,
    experiment_version TEXT NOT NULL,
    arm                TEXT NOT NULL CHECK (arm IN ('push', 'index')),
    assigned_at        TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (harness_kind, host_session_id, experiment_version)
);
CREATE INDEX idx_experiment_assignments_window ON experiment_assignments(experiment_version, assigned_at);

CREATE TABLE experiment_inputs (
    event_id   TEXT PRIMARY KEY REFERENCES delivery_events(id) ON DELETE CASCADE,
    input_kind TEXT NOT NULL CHECK (input_kind IN ('prompt', 'command', 'path')),
    content    TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX idx_experiment_inputs_expiry ON experiment_inputs(expires_at);

CREATE TABLE session_access_policies (
    session_id    TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    host_id       TEXT NOT NULL,
    subject_id    TEXT NOT NULL,
    project_id    TEXT NOT NULL,
    workspace_id  TEXT NOT NULL,
    host_instance TEXT NOT NULL,
    mode          TEXT NOT NULL CHECK (mode IN ('closed','read_only','read_write')),
    writer_id     TEXT NOT NULL DEFAULT '',
    recall        BOOLEAN NOT NULL,
    inject        BOOLEAN NOT NULL,
    capture       BOOLEAN NOT NULL,
    updated_at    TIMESTAMPTZ NOT NULL,
    touch         BOOLEAN NOT NULL DEFAULT true
);
CREATE INDEX idx_session_access_scope ON session_access_policies(host_id, subject_id, project_id, workspace_id, host_instance);

CREATE TABLE scoped_event_receipts (
    domain      TEXT NOT NULL,
    subject_id  TEXT NOT NULL,
    project_id  TEXT NOT NULL,
    event_key   TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    result_json TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (domain, subject_id, project_id, event_key)
);
