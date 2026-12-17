-- 0008: Craftwire compatibility evidence (P4.3, 2026-12-16).
-- The 0.11.2 docs cover MC 26.2 and 26.3 (VERIFIED); 26.4 is recorded
-- explicitly as UNVERIFIED until the P4 live gates prove it.
UPDATE plugin_catalog
SET compatibility = '{"26.2":"VERIFIED","26.3":"VERIFIED","26.4":"UNVERIFIED"}',
    notes = 'compat evidence: craftwire v0.11.2 docs 2026-12-16 (26.2/26.3 VERIFIED, 26.4 UNVERIFIED); source_url/sha VERIFY-IN-P2'
WHERE name = 'craftwire-paper' AND version = '0.11.2';
