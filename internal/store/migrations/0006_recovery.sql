-- 0006: startup recovery - durable reports plus the per-instance marks the
-- RECOVERED gate and the UI read (which instances came from mirrors, why an
-- instance failed at reconciliation).

ALTER TABLE instances ADD COLUMN recovered_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE instances ADD COLUMN failure_reason TEXT NOT NULL DEFAULT '';

CREATE TABLE recovery_reports (
    id                    TEXT PRIMARY KEY,
    mode                  TEXT NOT NULL CHECK (mode IN ('RECOVERED','RECOVERED_REBUILD')),
    report_path           TEXT NOT NULL,
    restored_from         TEXT NOT NULL DEFAULT '',
    conflicts_json        TEXT NOT NULL DEFAULT '[]',
    blocked_instances_json TEXT NOT NULL DEFAULT '[]',
    salvaged_instances_json TEXT NOT NULL DEFAULT '[]',
    created_at            TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    confirmed_at          TEXT
);
