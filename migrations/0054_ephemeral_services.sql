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
    PRIMARY KEY (capsule_id, name)
);

CREATE INDEX IF NOT EXISTS idx_capsule_services_capsule ON capsule_services(capsule_id, name);
