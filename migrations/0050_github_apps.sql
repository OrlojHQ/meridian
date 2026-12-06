-- One GitHub App per GitHub account (ADR 0074, amending ADR 0061).
--
-- A private GitHub App can be installed only on the account that owns it, so
-- a Station that serves a user account and an organization needs one App for
-- each. owner_login is unique without regard to case: a Station holds at most
-- one App per account, and creating another for that account replaces it.
--
-- The App that existed before this migration keeps the id 'station'. Its
-- sealed envelope binds that id as associated data, so it opens unchanged.
-- New Apps get generated ids.
--
-- Installations name the App they belong to. GitHub installation ids are
-- unique across Apps, so installation_id stays the primary key.

CREATE TABLE github_apps (
    id TEXT PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 64),
    app_id INTEGER NOT NULL UNIQUE CHECK (app_id > 0),
    slug TEXT NOT NULL,
    name TEXT NOT NULL,
    client_id TEXT NOT NULL,
    html_url TEXT NOT NULL,
    owner_login TEXT NOT NULL COLLATE NOCASE UNIQUE,
    owner_type TEXT NOT NULL CHECK (owner_type IN ('User', 'Organization')),
    webhook_active INTEGER NOT NULL CHECK (webhook_active IN (0, 1)),
    created_by TEXT NOT NULL,
    envelope_version INTEGER NOT NULL CHECK (envelope_version > 0),
    kek_id TEXT NOT NULL,
    kek_version INTEGER NOT NULL CHECK (kek_version > 0),
    nonce BLOB NOT NULL,
    ciphertext BLOB NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    resource_version INTEGER NOT NULL CHECK (resource_version > 0)
);

INSERT INTO github_apps (
    id, app_id, slug, name, client_id, html_url, owner_login, owner_type,
    webhook_active, created_by, envelope_version, kek_id, kek_version,
    nonce, ciphertext, created_at, updated_at, resource_version
)
SELECT
    id, app_id, slug, name, client_id, html_url, owner_login, owner_type,
    webhook_active, created_by, envelope_version, kek_id, kek_version,
    nonce, ciphertext, created_at, updated_at, resource_version
FROM github_app;

CREATE TABLE github_app_installations_next (
    installation_id INTEGER PRIMARY KEY CHECK (installation_id > 0),
    github_app_id TEXT NOT NULL REFERENCES github_apps(id) ON DELETE CASCADE,
    account_login TEXT NOT NULL,
    account_type TEXT NOT NULL CHECK (account_type IN ('User', 'Organization')),
    repository_selection TEXT NOT NULL CHECK (repository_selection IN ('all', 'selected')),
    suspended INTEGER NOT NULL CHECK (suspended IN (0, 1)),
    updated_at TEXT NOT NULL
);

INSERT INTO github_app_installations_next (
    installation_id, github_app_id, account_login, account_type,
    repository_selection, suspended, updated_at
)
SELECT
    installation_id, 'station', account_login, account_type,
    repository_selection, suspended, updated_at
FROM github_app_installations
WHERE EXISTS (SELECT 1 FROM github_apps WHERE id = 'station');

DROP TABLE github_app_installations;
DROP TABLE github_app;
ALTER TABLE github_app_installations_next RENAME TO github_app_installations;

CREATE INDEX github_app_installations_app ON github_app_installations(github_app_id);
