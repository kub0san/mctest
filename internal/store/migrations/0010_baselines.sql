-- 0010: baselines and the artifact reference authority.
-- A baseline is immutable once READY: a new revision is a new row. Rows are
-- inserted only after the staged capture has been hash-verified and moved into
-- place, so an interrupted capture is never half-registered.
-- artifact_refs is the single authority for "this sha256 is still needed":
-- every producer (baseline, instance, .bak, staging) records a ref in the same
-- SQLite transaction that makes the artifact durable.

CREATE TABLE baselines (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL CHECK (kind IN ('snapshot','baseline')),
    state         TEXT NOT NULL CHECK (state IN ('CREATING','READY','DELETING')),
    instance_id   TEXT REFERENCES instances(id) ON DELETE SET NULL,
    owner         TEXT NOT NULL DEFAULT '',
    dir           TEXT NOT NULL,
    manifest_json TEXT NOT NULL,
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX idx_baselines_owner ON baselines(owner);
CREATE INDEX idx_baselines_instance ON baselines(instance_id);

CREATE TABLE artifact_refs (
    sha256   TEXT NOT NULL,
    ref_type TEXT NOT NULL,
    ref_id   TEXT NOT NULL,
    PRIMARY KEY (sha256, ref_type, ref_id)
);
