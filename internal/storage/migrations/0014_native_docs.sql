-- Rebuildable, read-only projection of explicitly configured Claude memory
-- roots. These rows are independent of observations and their lifecycle.
CREATE TABLE native_docs (
    id TEXT PRIMARY KEY,
    root TEXT NOT NULL,
    path TEXT NOT NULL,
    project TEXT NOT NULL,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    doc_type TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL,
    size INTEGER NOT NULL CHECK(size >= 0),
    modified_at DATETIME NOT NULL,
    indexed_at DATETIME NOT NULL,
    UNIQUE(root, path)
);

CREATE INDEX idx_native_docs_scope ON native_docs(root, project);

CREATE VIRTUAL TABLE native_docs_fts USING fts5(
    name, description, body,
    content='native_docs',
    content_rowid='rowid',
    tokenize='porter unicode61'
);

CREATE TRIGGER native_docs_ai AFTER INSERT ON native_docs BEGIN
    INSERT INTO native_docs_fts(rowid, name, description, body)
    VALUES (new.rowid, new.name, new.description, new.body);
END;

CREATE TRIGGER native_docs_ad AFTER DELETE ON native_docs BEGIN
    INSERT INTO native_docs_fts(native_docs_fts, rowid, name, description, body)
    VALUES ('delete', old.rowid, old.name, old.description, old.body);
END;

CREATE TRIGGER native_docs_au AFTER UPDATE OF name, description, body ON native_docs BEGIN
    INSERT INTO native_docs_fts(native_docs_fts, rowid, name, description, body)
    VALUES ('delete', old.rowid, old.name, old.description, old.body);
    INSERT INTO native_docs_fts(rowid, name, description, body)
    VALUES (new.rowid, new.name, new.description, new.body);
END;
