-- 0018: at most one migration saga may be active at a time (#44).
-- Two `mctest migrate cutover` drivers (or a daemon and a CLI) could each
-- select-then-insert an active saga and drive the same cutover in parallel.
-- The partial unique index makes the database itself refuse a second active
-- saga, so a concurrent driver fails closed instead of racing.
CREATE UNIQUE INDEX IF NOT EXISTS idx_migration_saga_single_active
    ON migration_saga ((1))
    WHERE state IN ('running', 'awaiting_decision');
