-- 0015: persisted §18 verification gate results, keyed by migration instance.
-- The cutover refuses to proceed unless a green gate result exists for the
-- instance under cutover (R2). This replaces the unverified --gates-ok
-- attestation, which could fabricate a green gate that never ran against the
-- instance.
CREATE TABLE migration_gates (
    instance_id TEXT NOT NULL,
    gates_ok    INTEGER NOT NULL DEFAULT 0,
    ran_at      TEXT NOT NULL,
    evidence    TEXT NOT NULL DEFAULT '[]',
    PRIMARY KEY (instance_id)
);
