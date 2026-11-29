-- Standing lead merge-driven work queues (ADR 0070).
--
-- A standing lead's CoordinationGrant may hold at most one bounded work queue
-- of ordered coding tasks. Item prompts, optional GitHub issue references, and
-- optional harness/model overrides are sealed as one AES-GCM ciphertext under
-- the installation key; this migration stores none of them in plaintext.
--
-- Owners never change except by a departed-member transfer (ADR 0046):
-- each owner trigger allows exactly the move that owner_transfers names.

CREATE TABLE work_queues (
    grant_id TEXT PRIMARY KEY REFERENCES coordination_grants(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    owner_user_id TEXT NOT NULL DEFAULT '' REFERENCES users(id),
    max_concurrent INTEGER NOT NULL CHECK (max_concurrent BETWEEN 1 AND 8),
    failure_pause_threshold INTEGER NOT NULL CHECK (failure_pause_threshold BETWEEN 1 AND 10),
    paused INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0, 1)),
    pause_reason TEXT NOT NULL DEFAULT '' CHECK (pause_reason IN ('', 'operator', 'failure_threshold')),
    consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    resource_version INTEGER NOT NULL CHECK (resource_version > 0),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    CHECK (paused = 1 OR pause_reason = '')
);

CREATE INDEX work_queues_project ON work_queues(project_id);

CREATE TRIGGER work_queues_owner_insert
BEFORE INSERT ON work_queues
WHEN EXISTS (SELECT 1 FROM coordination_grants WHERE id = NEW.grant_id)
    AND (
        NEW.owner_user_id IS NOT (SELECT owner_user_id FROM coordination_grants WHERE id = NEW.grant_id)
        OR NEW.project_id IS NOT (SELECT project_id FROM coordination_grants WHERE id = NEW.grant_id)
    )
BEGIN
    SELECT RAISE(ABORT, 'owner violation');
END;

CREATE TRIGGER work_queues_owner_immutable
BEFORE UPDATE OF owner_user_id, project_id ON work_queues
WHEN NEW.project_id IS NOT OLD.project_id
    OR (NEW.owner_user_id IS NOT OLD.owner_user_id
        AND NOT EXISTS (
            SELECT 1 FROM owner_transfers
            WHERE id = 1 AND from_user = OLD.owner_user_id AND to_user = NEW.owner_user_id
        ))
BEGIN
    SELECT RAISE(ABORT, 'owner immutable');
END;

CREATE TABLE work_queue_items (
    id TEXT PRIMARY KEY,
    grant_id TEXT NOT NULL REFERENCES work_queues(grant_id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    owner_user_id TEXT NOT NULL DEFAULT '' REFERENCES users(id),
    position INTEGER NOT NULL CHECK (position >= 0),
    title TEXT NOT NULL CHECK (length(title) BETWEEN 1 AND 160),
    after_item_id TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN (
        'queued', 'in_progress', 'pr_open', 'done', 'failed', 'skipped'
    )),
    created_by TEXT NOT NULL CHECK (created_by IN ('operator', 'lead')),
    link_id TEXT NOT NULL DEFAULT '',
    capsule_id TEXT NOT NULL DEFAULT '',
    pull_number INTEGER NOT NULL DEFAULT 0 CHECK (pull_number >= 0),
    pull_url TEXT NOT NULL DEFAULT '',
    failure_reason TEXT NOT NULL DEFAULT '' CHECK (length(failure_reason) <= 128),
    content_nonce BLOB NOT NULL,
    content_ciphertext BLOB NOT NULL,
    dispatched_at TEXT NOT NULL DEFAULT '',
    completed_at TEXT NOT NULL DEFAULT '',
    resource_version INTEGER NOT NULL CHECK (resource_version > 0),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX work_queue_items_grant_pos ON work_queue_items(grant_id, position, created_at, id);
CREATE INDEX work_queue_items_capsule ON work_queue_items(capsule_id) WHERE capsule_id <> '';
CREATE INDEX work_queue_items_link ON work_queue_items(link_id) WHERE link_id <> '';
CREATE INDEX work_queue_items_lead_rate ON work_queue_items(grant_id, created_by, created_at);

CREATE TRIGGER work_queue_items_owner_insert
BEFORE INSERT ON work_queue_items
WHEN NEW.owner_user_id IS NOT (SELECT owner_user_id FROM work_queues WHERE grant_id = NEW.grant_id)
    OR NEW.project_id IS NOT (SELECT project_id FROM work_queues WHERE grant_id = NEW.grant_id)
BEGIN
    SELECT RAISE(ABORT, 'owner violation');
END;

CREATE TRIGGER work_queue_items_owner_immutable
BEFORE UPDATE OF owner_user_id, grant_id, project_id ON work_queue_items
WHEN NEW.grant_id IS NOT OLD.grant_id
    OR NEW.project_id IS NOT OLD.project_id
    OR (NEW.owner_user_id IS NOT OLD.owner_user_id
        AND NOT EXISTS (
            SELECT 1 FROM owner_transfers
            WHERE id = 1 AND from_user = OLD.owner_user_id AND to_user = NEW.owner_user_id
        ))
BEGIN
    SELECT RAISE(ABORT, 'owner immutable');
END;
