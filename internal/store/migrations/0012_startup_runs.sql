-- 0012: startup timing.
-- One row per start attempt that reached a terminal outcome (READY or FAILED):
-- millis is ready_at - started_at in milliseconds and is never negative.

CREATE TABLE startup_runs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
    started_at  TEXT NOT NULL,
    ready_at    TEXT NOT NULL,
    millis      INTEGER NOT NULL CHECK (millis >= 0),
    outcome     TEXT NOT NULL CHECK (outcome IN ('ready', 'failed'))
);

CREATE INDEX idx_startup_runs_instance ON startup_runs(instance_id);
