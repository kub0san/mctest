-- 0005: plugin catalog and named sets. Entries with unknown upstream URL or
-- sha256 are UNVERIFIED and never enabled by default; P2 verifies each before
-- a set may include it.

CREATE TABLE plugin_catalog (
    name          TEXT NOT NULL,
    version       TEXT NOT NULL,
    source_url    TEXT NOT NULL DEFAULT '',
    sha256        TEXT NOT NULL DEFAULT '',
    plugin_set    TEXT NOT NULL DEFAULT '',
    compatibility TEXT NOT NULL DEFAULT '{}', -- JSON: mcVersion -> VERIFIED|UNVERIFIED|INCOMPATIBLE
    depends       TEXT NOT NULL DEFAULT '[]',
    softdepends   TEXT NOT NULL DEFAULT '[]',
    verified_at   TEXT,
    is_default    INTEGER NOT NULL DEFAULT 1,
    notes         TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (name, version)
);

CREATE TABLE plugin_sets (
    id   TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE
);

INSERT INTO plugin_sets(id, name) VALUES ('bridges', 'bridges'), ('utility', 'utility'), ('projects', 'projects');

-- Bridge set. Craftwire compatibility evidence: v0.11.2 docs list MC 26.2/26.3.
INSERT INTO plugin_catalog(name, version, plugin_set, compatibility, verified_at, notes) VALUES
 ('craftwire-paper', '0.11.2', 'bridges', '{"26.2":"VERIFIED","26.3":"VERIFIED"}', strftime('%Y-%m-%dT%H:%M:%fZ','now'), 'compat evidence: craftwire v0.11.2 docs 2026-12-16; source_url/sha VERIFY-IN-P2'),
 ('DeveloperMCP', '2.0.0', 'bridges', '{}', NULL, 'VERIFY-IN-P2'),
 ('minecraft-mcp-paper', '0.1.0', 'bridges', '{}', NULL, 'VERIFY-IN-P2; console dispatch known broken - inspection only');

-- Utility set.
INSERT INTO plugin_catalog(name, version, plugin_set, notes) VALUES
 ('packetevents', '2.14.0', 'utility', 'VERIFY-IN-P2'),
 ('WorldEdit', '7.4.6', 'utility', 'VERIFY-IN-P2'),
 ('WorldGuard', '7.0.20', 'utility', 'VERIFY-IN-P2'),
 ('Multiverse-Core', '5.8.2', 'utility', 'VERIFY-IN-P2'),
 ('Citizens', '2.0.45-b4282', 'utility', 'VERIFY-IN-P2'),
 ('BetterModel', '3.8.0-paper', 'utility', 'VERIFY-IN-P2');

-- Project jars are deployed dynamically from registered builds (project registry).
INSERT INTO plugin_catalog(name, version, plugin_set, notes) VALUES
 ('pvp-core', 'dynamic', 'projects', 'deployed from C:\Projects\pvp-core build'),
 ('login-core', 'dynamic', 'projects', 'deployed from C:\Projects\login-core build'),
 ('battlegrounds-core', 'dynamic', 'projects', 'deployed from C:\Projects\battlegrounds-core build');
