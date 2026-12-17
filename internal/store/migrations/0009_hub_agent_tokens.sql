-- 0009: per-agent Craftwire hub tokens. Metadata only: the token itself is
-- written to credentials/hub/agents/<name>.token and only its SHA-256 hash is
-- kept here.
CREATE TABLE hub_agent_tokens (
    name          TEXT PRIMARY KEY,
    credential_id TEXT NOT NULL,
    role          TEXT NOT NULL,
    tools         TEXT NOT NULL DEFAULT '[]',
    token_sha256  TEXT NOT NULL,
    file_path     TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    rotated_at    TEXT
);

CREATE INDEX hub_agent_tokens_credential ON hub_agent_tokens(credential_id);
