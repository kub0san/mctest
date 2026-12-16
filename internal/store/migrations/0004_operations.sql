-- 0004: managed instances, operations and create reservations.
-- instances is the daemon's authority for lifecycle state; operations persist
-- long-running mutations (one mutating op per instance via a partial unique
-- index); reservations make quota-check + slot + operation + instance atomic.

CREATE TABLE instances (
    id                   TEXT PRIMARY KEY,
    state                TEXT NOT NULL,
    category             TEXT NOT NULL CHECK (category IN ('persistent','temporary')),
    owner                TEXT NOT NULL,
    credential_id        TEXT REFERENCES credentials(id) ON DELETE SET NULL,
    session_id           TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    cleanup_policy       TEXT NOT NULL DEFAULT '',
    ttl_hours            INTEGER NOT NULL DEFAULT 0,
    expires_at           TEXT,
    last_activity_at     TEXT,
    cleanup_requested_at TEXT,
    terminal_intent      TEXT NOT NULL DEFAULT 'none' CHECK (terminal_intent IN ('none','destroy')),
    protected_persistent INTEGER NOT NULL DEFAULT 0,
    slot                 INTEGER,
    heap_mb              INTEGER NOT NULL DEFAULT 0,
    dir                  TEXT NOT NULL DEFAULT '',
    pid                  INTEGER NOT NULL DEFAULT 0,
    created_at           TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at           TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE INDEX idx_instances_owner ON instances(owner);
CREATE INDEX idx_instances_state ON instances(state);

CREATE TABLE operations (
    id                      TEXT PRIMARY KEY,
    kind                    TEXT NOT NULL,
    instance_id             TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
    state                   TEXT NOT NULL CHECK (state IN ('queued','running','succeeded','failed')),
    progress                INTEGER NOT NULL DEFAULT 0,
    error_json              TEXT,
    desired_terminal_action TEXT NOT NULL DEFAULT 'none' CHECK (desired_terminal_action IN ('none','destroy')),
    created_at              TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at              TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

-- One mutating operation per instance; finished rows free the slot.
CREATE UNIQUE INDEX idx_operations_one_mutating ON operations(instance_id)
    WHERE state IN ('queued','running');
CREATE INDEX idx_operations_instance ON operations(instance_id);

CREATE TABLE reservations (
    id                  TEXT PRIMARY KEY,
    instance_id         TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
    operation_id        TEXT NOT NULL REFERENCES operations(id) ON DELETE CASCADE,
    heap_mb             INTEGER NOT NULL,
    non_heap_mb         INTEGER NOT NULL,
    disk_estimate_bytes INTEGER NOT NULL,
    slot                INTEGER NOT NULL,
    -- autostart=false reserves slot+disk but not running-process RAM; the
    -- start operation flips this after RecheckStartTx succeeds.
    counts_ram          INTEGER NOT NULL DEFAULT 1,
    state               TEXT NOT NULL DEFAULT 'held',
    created_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    released_at         TEXT
);

CREATE INDEX idx_reservations_live ON reservations(instance_id) WHERE released_at IS NULL;
