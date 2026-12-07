-- Ephemeral Station MCP servers (ADR 0075).
--
-- A server belongs to one user. Its name is unique for that user. image is
-- the reference the user typed; resolved_image is the immutable
-- name@sha256:… digest every container starts from. Secrets are sealed
-- envelopes (env and mount-path files separately). The catalog is the last
-- probe and holds tool schemas, not secret values.
--
-- owner_user_id matches the rest of the schema so a departed-member transfer
-- can move the row. The envelope binds the owner, so the application
-- re-seals it for the new owner in that same transaction.
--
-- Project authorization is a separate row. A Capsule pins the servers it
-- was allowed at creation; later Project edits do not rewrite the pin.

CREATE TABLE mcp_servers (
    id TEXT PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 128),
    owner_user_id TEXT NOT NULL REFERENCES users(id),
    name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 48),
    image TEXT NOT NULL CHECK (length(image) BETWEEN 1 AND 512),
    resolved_image TEXT NOT NULL CHECK (length(resolved_image) BETWEEN 1 AND 512),
    command_json TEXT NOT NULL DEFAULT '[]',
    args_json TEXT NOT NULL DEFAULT '[]',
    idle_timeout_seconds INTEGER NOT NULL CHECK (idle_timeout_seconds >= 0 AND idle_timeout_seconds <= 86400),
    envelope_version INTEGER NOT NULL DEFAULT 0 CHECK (envelope_version >= 0),
    kek_id TEXT NOT NULL DEFAULT '',
    kek_version INTEGER NOT NULL DEFAULT 0 CHECK (kek_version >= 0),
    env_nonce BLOB,
    env_ciphertext BLOB,
    files_nonce BLOB,
    files_ciphertext BLOB,
    catalog_json TEXT NOT NULL DEFAULT '{}',
    catalog_probed_at TEXT NOT NULL DEFAULT '',
    tool_policies_json TEXT NOT NULL DEFAULT '{}',
    resource_version INTEGER NOT NULL CHECK (resource_version > 0),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (owner_user_id, name),
    CHECK ((env_ciphertext IS NULL) = (env_nonce IS NULL)),
    CHECK ((files_ciphertext IS NULL) = (files_nonce IS NULL)),
    CHECK (
        (env_ciphertext IS NULL AND files_ciphertext IS NULL AND envelope_version = 0 AND kek_id = '')
        OR (envelope_version > 0 AND kek_id <> '' AND kek_version > 0)
    )
);

CREATE INDEX mcp_servers_owner ON mcp_servers(owner_user_id);

CREATE TRIGGER mcp_servers_owner_insert
BEFORE INSERT ON mcp_servers
WHEN NOT EXISTS (SELECT 1 FROM users WHERE id = NEW.owner_user_id)
BEGIN
    SELECT RAISE(ABORT, 'owner missing');
END;

CREATE TRIGGER mcp_servers_owner_immutable
BEFORE UPDATE OF owner_user_id ON mcp_servers
WHEN NEW.owner_user_id IS NOT OLD.owner_user_id
    AND NOT EXISTS (
        SELECT 1 FROM owner_transfers
        WHERE id = 1 AND from_user = OLD.owner_user_id AND to_user = NEW.owner_user_id
    )
BEGIN
    SELECT RAISE(ABORT, 'owner immutable');
END;

CREATE TABLE project_mcp_servers (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    mcp_server_id TEXT NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
    policy_overrides_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, mcp_server_id)
);

CREATE INDEX project_mcp_servers_server ON project_mcp_servers(mcp_server_id);

CREATE TRIGGER project_mcp_servers_owner_insert
BEFORE INSERT ON project_mcp_servers
WHEN EXISTS (SELECT 1 FROM projects WHERE id = NEW.project_id)
    AND EXISTS (SELECT 1 FROM mcp_servers WHERE id = NEW.mcp_server_id)
    AND (SELECT owner_user_id FROM projects WHERE id = NEW.project_id)
        IS NOT (SELECT owner_user_id FROM mcp_servers WHERE id = NEW.mcp_server_id)
BEGIN
    SELECT RAISE(ABORT, 'owner violation');
END;

CREATE TABLE capsule_mcp_servers (
    capsule_id TEXT NOT NULL REFERENCES capsules(id) ON DELETE CASCADE,
    mcp_server_id TEXT NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
    server_name TEXT NOT NULL CHECK (length(server_name) BETWEEN 1 AND 48),
    created_at TEXT NOT NULL,
    PRIMARY KEY (capsule_id, mcp_server_id)
);

CREATE INDEX capsule_mcp_servers_server ON capsule_mcp_servers(mcp_server_id);

CREATE TRIGGER capsule_mcp_servers_owner_insert
BEFORE INSERT ON capsule_mcp_servers
WHEN EXISTS (SELECT 1 FROM capsules WHERE id = NEW.capsule_id)
    AND EXISTS (SELECT 1 FROM mcp_servers WHERE id = NEW.mcp_server_id)
    AND (SELECT owner_user_id FROM capsules WHERE id = NEW.capsule_id)
        IS NOT (SELECT owner_user_id FROM mcp_servers WHERE id = NEW.mcp_server_id)
BEGIN
    SELECT RAISE(ABORT, 'owner violation');
END;
