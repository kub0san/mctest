-- 0011: project build records.
-- A row is the daemon's provenance claim for one jar it built: Deploy accepts
-- a jar only when its sha256 names a row here (or the approved custom-JAR
-- route resolved it). The log is the bounded, redacted build output.

CREATE TABLE project_builds (
    id         TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    sha256     TEXT NOT NULL,
    jar_path   TEXT NOT NULL,
    size       INTEGER NOT NULL,
    log        TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX idx_project_builds_sha ON project_builds(sha256);
