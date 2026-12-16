-- 0003: port slot reservations. Unique constraints on every allocated port
-- column (not just the slot index) make duplicate reservations impossible.

CREATE TABLE ports (
    instance_id TEXT PRIMARY KEY,
    slot        INTEGER NOT NULL,
    game        INTEGER NOT NULL,
    devmcp      INTEGER NOT NULL,
    paperws     INTEGER NOT NULL,
    UNIQUE(slot),
    UNIQUE(game),
    UNIQUE(devmcp),
    UNIQUE(paperws)
);
