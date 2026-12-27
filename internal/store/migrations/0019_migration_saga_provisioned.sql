-- 0019: record whether a saga's new global was provisioned by the saga itself
-- (#35). An abort before the commit point must clean up only an instance the
-- saga created; an operator-supplied --instance is not the saga's to delete.
-- Existing rows default to 0 (not owned by the saga), so an old saga never
-- deletes something it did not create.
ALTER TABLE migration_saga ADD COLUMN provisioned INTEGER NOT NULL DEFAULT 0;
