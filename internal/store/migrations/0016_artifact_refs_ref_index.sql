-- 0016: artifact_refs is looked up by ref_id on every baseline delete and
-- restore release, but the primary key (sha256, ref_type, ref_id) cannot serve
-- that predicate: without this index each delete scans the whole table.

CREATE INDEX idx_artifact_refs_ref ON artifact_refs(ref_id);
