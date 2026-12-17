-- 0013: P6.3 (Task 42) - minecraft-mcp-paper is OUT of the default bridge set.
-- Console dispatch is known broken (R17) and none of its 20 advertised tools
-- has a proving test yet (enumerated in internal/daemon/migration/gates.go).
-- It stays explicitly includable as an optional bridge; move it back to
-- 'bridges' only when every advertised capability is proven by a test.
INSERT INTO plugin_sets(id, name) VALUES ('optional', 'optional');

UPDATE plugin_catalog
   SET plugin_set = 'optional',
       notes = notes || '; P6.3: optional, not a default bridge (unproven capabilities)'
 WHERE name = 'minecraft-mcp-paper';
