-- 0001: foundational metadata table.
-- Domain tables (instances, ports, operations, events, sessions, baselines,
-- plugin catalog, java runtimes) are added by their owning tasks' migrations.
CREATE TABLE app_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
