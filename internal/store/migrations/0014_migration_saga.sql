-- 0014: the durable cutover saga (P6.4, §18 step 3, R22).
-- The saga record is the single source of truth for one cutover: the last
-- completed step, the direction (forward or rollback), the persisted operator
-- decisions and the two markers that cannot be undone (old_stopped_at is the
-- commit point, delete_committed_at the irreversible boundary).
-- The journal records a before and an after entry around every external side
-- effect, so a resumed daemon can tell an in-flight step from a completed one
-- and inspect the real files, ports, processes and DB before acting.

CREATE TABLE migration_saga (
    id                  TEXT PRIMARY KEY,
    state               TEXT NOT NULL DEFAULT 'running'
        CHECK (state IN ('running','awaiting_decision','done','rolled_back','aborted')),
    step                TEXT NOT NULL DEFAULT '',
    pending_step        TEXT NOT NULL DEFAULT '',
    direction           TEXT NOT NULL DEFAULT 'forward'
        CHECK (direction IN ('forward','rollback')),
    gates_ok            INTEGER NOT NULL DEFAULT 0,
    confirm_delete      INTEGER NOT NULL DEFAULT 0,
    old_root            TEXT NOT NULL DEFAULT '',
    new_instance_id     TEXT NOT NULL DEFAULT '',
    old_craftwire_name  TEXT NOT NULL DEFAULT '',
    baseline_id         TEXT NOT NULL DEFAULT '',
    bridge_result_json  TEXT NOT NULL DEFAULT '',
    decisions_json      TEXT NOT NULL DEFAULT '{}',
    old_stopped_at      TEXT,
    delete_started_at   TEXT,
    delete_committed_at TEXT,
    created_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE TABLE migration_journal (
    seq     INTEGER PRIMARY KEY AUTOINCREMENT,
    saga_id TEXT NOT NULL REFERENCES migration_saga(id) ON DELETE CASCADE,
    step    TEXT NOT NULL,
    phase   TEXT NOT NULL CHECK (phase IN ('before','after')),
    detail  TEXT NOT NULL DEFAULT '',
    at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX idx_migration_journal_saga ON migration_journal(saga_id, seq);
