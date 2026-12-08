CREATE TABLE IF NOT EXISTS project_services (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    preset TEXT NOT NULL CHECK (preset IN ('postgres', 'redis', 'minio', 'custom')),
    image TEXT NOT NULL,
    resolved_image TEXT NOT NULL,
    port INTEGER NOT NULL CHECK (port >= 1024 AND port <= 65535 AND port NOT IN (7777, 7778)),
    env_json TEXT NOT NULL DEFAULT '{}',
    capsule_env_json TEXT NOT NULL DEFAULT '{}',
    envelope_version INTEGER NOT NULL DEFAULT 0,
    kek_id TEXT NOT NULL DEFAULT '',
    kek_version INTEGER NOT NULL DEFAULT 0,
    env_nonce BLOB,
    env_ciphertext BLOB,
    memory_mb INTEGER NOT NULL DEFAULT 512 CHECK (memory_mb >= 64 AND memory_mb <= 2048),
    tmpfs_paths_json TEXT NOT NULL DEFAULT '[]',
    init_sql TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    resource_version INTEGER NOT NULL DEFAULT 1 CHECK (resource_version >= 1),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (project_id, name),
    UNIQUE (project_id, port)
);

CREATE INDEX IF NOT EXISTS idx_project_services_project ON project_services(project_id, name);

CREATE TABLE IF NOT EXISTS capsule_services (
    capsule_id TEXT NOT NULL REFERENCES capsules(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    preset TEXT NOT NULL CHECK (preset IN ('postgres', 'redis', 'minio', 'custom')),
    resolved_image TEXT NOT NULL,
    port INTEGER NOT NULL CHECK (port >= 1024 AND port <= 65535 AND port NOT IN (7777, 7778)),
    memory_mb INTEGER NOT NULL DEFAULT 512 CHECK (memory_mb >= 64 AND memory_mb <= 2048),
    env_json TEXT NOT NULL DEFAULT '{}',
    capsule_env_json TEXT NOT NULL DEFAULT '{}',
    tmpfs_paths_json TEXT NOT NULL DEFAULT '[]',
    init_sql TEXT NOT NULL DEFAULT '',
    envelope_version INTEGER NOT NULL DEFAULT 0,
    kek_id TEXT NOT NULL DEFAULT '',
    kek_version INTEGER NOT NULL DEFAULT 0,
    env_nonce BLOB,
    env_ciphertext BLOB,
    cred_envelope_version INTEGER NOT NULL DEFAULT 0,
    cred_kek_id TEXT NOT NULL DEFAULT '',
    cred_kek_version INTEGER NOT NULL DEFAULT 0,
    cred_nonce BLOB,
    cred_ciphertext BLOB,
    state TEXT NOT NULL DEFAULT 'starting' CHECK (state IN ('starting', 'ready', 'stopped', 'failed')),
    failure_message TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (capsule_id, name),
    UNIQUE (capsule_id, port)
);

CREATE INDEX IF NOT EXISTS idx_capsule_services_capsule ON capsule_services(capsule_id, name);

-- Widen the startup phase vocabulary with starting_services. SQLite cannot
-- alter a CHECK constraint, so the table is rebuilt with its owner triggers.
CREATE TABLE capsule_startup_next (
    capsule_id TEXT PRIMARY KEY REFERENCES capsules(id),
    phase TEXT NOT NULL CHECK (phase IN (
        'pulling_image', 'creating_capsule', 'starting_services',
        'starting_harness', 'connecting'
    )),
    phases TEXT NOT NULL CHECK (length(phases) BETWEEN 1 AND 128),
    current_bytes INTEGER NOT NULL DEFAULT 0 CHECK (
        current_bytes >= 0 AND current_bytes <= 1099511627776
    ),
    total_bytes INTEGER NOT NULL DEFAULT 0 CHECK (
        total_bytes >= 0 AND total_bytes <= 1099511627776
    ),
    updated_at TEXT NOT NULL,
    owner_user_id TEXT NOT NULL DEFAULT ''
);

INSERT INTO capsule_startup_next (
    capsule_id, phase, phases, current_bytes, total_bytes, updated_at, owner_user_id
)
SELECT capsule_id, phase, phases, current_bytes, total_bytes, updated_at, owner_user_id
FROM capsule_startup;

DROP TABLE capsule_startup;
ALTER TABLE capsule_startup_next RENAME TO capsule_startup;

CREATE TRIGGER capsule_startup_owner_insert
BEFORE INSERT ON capsule_startup
WHEN EXISTS (SELECT 1 FROM capsules WHERE id = NEW.capsule_id)
    AND NEW.owner_user_id IS NOT (SELECT owner_user_id FROM capsules WHERE id = NEW.capsule_id)
BEGIN
    SELECT RAISE(ABORT, 'owner violation');
END;

CREATE TRIGGER capsule_startup_owner_immutable
BEFORE UPDATE OF owner_user_id ON capsule_startup
WHEN NEW.owner_user_id IS NOT OLD.owner_user_id
    AND NOT EXISTS (
        SELECT 1 FROM owner_transfers
        WHERE id = 1 AND from_user = OLD.owner_user_id AND to_user = NEW.owner_user_id
    )
BEGIN
    SELECT RAISE(ABORT, 'owner immutable');
END;

-- Allow 'service_reset' as a Capsule maintenance state so Pause, Delete, and
-- other maintenance wait for a companion service reset to finish (ADR 0077).
ALTER TABLE capsules ADD COLUMN maintenance_next TEXT NOT NULL DEFAULT ''
    CHECK (maintenance_next IN ('', 'capture', 'seal', 'restore', 'upgrading', 'service_reset'));
UPDATE capsules SET maintenance_next = maintenance;
DROP INDEX capsules_idle_candidates;
ALTER TABLE capsules DROP COLUMN maintenance;
ALTER TABLE capsules RENAME COLUMN maintenance_next TO maintenance;
CREATE INDEX capsules_idle_candidates
    ON capsules(state, desired_state, maintenance, last_activity_at, id);
