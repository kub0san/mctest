-- 0002: credentials and authoritative agent sessions.

CREATE TABLE credentials (
    id           TEXT PRIMARY KEY,
    class        TEXT NOT NULL CHECK (class IN ('admin','agent')),
    name         TEXT NOT NULL,
    allow_build  INTEGER NOT NULL DEFAULT 0,
    token_sha256 TEXT NOT NULL UNIQUE,
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    expires_at   TEXT
);

CREATE TABLE sessions (
    id              TEXT PRIMARY KEY,
    credential_id   TEXT NOT NULL REFERENCES credentials(id) ON DELETE CASCADE,
    external_id     TEXT,
    owner           TEXT NOT NULL,
    created_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    last_seen_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    lease_expires_at TEXT NOT NULL,
    closed_at       TEXT
);

CREATE INDEX idx_sessions_credential ON sessions(credential_id);
CREATE INDEX idx_sessions_lease ON sessions(lease_expires_at) WHERE closed_at IS NULL;
