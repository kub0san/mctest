-- 0017: project build retention.
-- The newest N builds per project are kept (retention_max_project_builds);
-- this index serves the per-project ORDER BY created_at DESC scan and the
-- delete that follows it.

CREATE INDEX idx_project_builds_project_created ON project_builds(project_id, created_at);
