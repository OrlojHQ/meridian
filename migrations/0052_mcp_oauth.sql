-- Station-brokered OAuth for ephemeral MCP servers (ADR 0076).
--
-- The refresh token and the current access token live in one sealed
-- envelope. The authenticated data binds the owner, the server id, and the
-- server name. Columns besides the nonce and ciphertext are metadata:
-- status, the public client id, the endpoints, and where the access token
-- is injected. They are not the token.

ALTER TABLE mcp_servers ADD COLUMN oauth_status TEXT NOT NULL DEFAULT ''
    CHECK (oauth_status IN ('', 'connected', 'needs_reconnect'));
ALTER TABLE mcp_servers ADD COLUMN oauth_authorize_url TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_servers ADD COLUMN oauth_token_url TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_servers ADD COLUMN oauth_client_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_servers ADD COLUMN oauth_scopes TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_servers ADD COLUMN oauth_injection TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_servers ADD COLUMN oauth_kek_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_servers ADD COLUMN oauth_kek_version INTEGER NOT NULL DEFAULT 0 CHECK (oauth_kek_version >= 0);
ALTER TABLE mcp_servers ADD COLUMN oauth_nonce BLOB;
ALTER TABLE mcp_servers ADD COLUMN oauth_ciphertext BLOB;
ALTER TABLE mcp_servers ADD COLUMN oauth_expires_at TEXT NOT NULL DEFAULT '';

CREATE TRIGGER mcp_servers_oauth_pair_insert
BEFORE INSERT ON mcp_servers
WHEN (NEW.oauth_ciphertext IS NULL) != (NEW.oauth_nonce IS NULL)
BEGIN
    SELECT RAISE(ABORT, 'oauth envelope');
END;

CREATE TRIGGER mcp_servers_oauth_pair_update
BEFORE UPDATE ON mcp_servers
WHEN (NEW.oauth_ciphertext IS NULL) != (NEW.oauth_nonce IS NULL)
BEGIN
    SELECT RAISE(ABORT, 'oauth envelope');
END;
