-- Host-authorized capabilities are attached to one exact, already-bound
-- session. Legacy sessions intentionally have no row and retain legacy policy.
CREATE TABLE session_access_policies (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    host_id TEXT NOT NULL,
    subject_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    workspace_id TEXT NOT NULL,
    host_instance TEXT NOT NULL,
    mode TEXT NOT NULL CHECK(mode IN ('closed','read_only','read_write')),
    writer_id TEXT NOT NULL DEFAULT '',
    recall INTEGER NOT NULL CHECK(recall IN (0,1)),
    inject INTEGER NOT NULL CHECK(inject IN (0,1)),
    capture INTEGER NOT NULL CHECK(capture IN (0,1)),
    updated_at DATETIME NOT NULL
);
CREATE INDEX idx_session_access_scope ON session_access_policies(host_id,subject_id,project_id,workspace_id,host_instance);

-- Event receipts provide durable replay/conflict identity. Mutating adapters
-- insert their receipt in the same transaction as the domain write.
CREATE TABLE scoped_event_receipts (
    domain TEXT NOT NULL,
    subject_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    event_key TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    result_json TEXT NOT NULL,
    created_at DATETIME NOT NULL,
    PRIMARY KEY(domain,subject_id,project_id,event_key)
);
