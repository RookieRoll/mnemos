-- A decision event records candidates separately from final output and from
-- host-confirmed delivery. Raw prompts and commands live only in the opt-in
-- input table below, never in the ordinary event.
CREATE TABLE delivery_events (
    id TEXT PRIMARY KEY,
    created_at DATETIME NOT NULL,
    channel TEXT NOT NULL,
    host_session_id TEXT,
    session_id TEXT,
    agent_id TEXT NOT NULL DEFAULT '',
    project TEXT,
    arm TEXT CHECK(arm IS NULL OR arm IN ('push', 'index')),
    policy_version TEXT NOT NULL DEFAULT '',
    candidate_count INTEGER NOT NULL DEFAULT 0 CHECK(candidate_count >= 0),
    candidate_ids TEXT NOT NULL DEFAULT '[]',
    displayed_ids TEXT NOT NULL DEFAULT '[]',
    host_confirmed INTEGER NOT NULL DEFAULT 0 CHECK(host_confirmed IN (0, 1)),
    chars INTEGER NOT NULL DEFAULT 0 CHECK(chars >= 0)
);

CREATE INDEX idx_delivery_events_host ON delivery_events(host_session_id, created_at)
    WHERE host_session_id IS NOT NULL;
CREATE INDEX idx_delivery_events_time ON delivery_events(created_at);

-- The assignment key includes the experiment's version/window so policy
-- changes cannot silently pool incompatible sessions in one comparison.
CREATE TABLE experiment_assignments (
    harness_kind TEXT NOT NULL,
    host_session_id TEXT NOT NULL,
    experiment_version TEXT NOT NULL,
    arm TEXT NOT NULL CHECK(arm IN ('push', 'index')),
    assigned_at DATETIME NOT NULL,
    PRIMARY KEY(harness_kind, host_session_id, experiment_version)
);

CREATE INDEX idx_experiment_assignments_window
    ON experiment_assignments(experiment_version, assigned_at);

-- Content is absent unless the caller explicitly enabled collection.
CREATE TABLE experiment_inputs (
    event_id TEXT PRIMARY KEY REFERENCES delivery_events(id) ON DELETE CASCADE,
    input_kind TEXT NOT NULL CHECK(input_kind IN ('prompt', 'command', 'path')),
    content TEXT NOT NULL,
    expires_at DATETIME NOT NULL
);

CREATE INDEX idx_experiment_inputs_expiry ON experiment_inputs(expires_at);
