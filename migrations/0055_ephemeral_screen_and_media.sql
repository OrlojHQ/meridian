ALTER TABLE projects ADD COLUMN screen_enabled INTEGER NOT NULL DEFAULT 0 CHECK (screen_enabled IN (0, 1));
ALTER TABLE projects ADD COLUMN screen_egress TEXT NOT NULL DEFAULT 'public' CHECK (screen_egress IN ('public', 'capsule_only'));

CREATE TABLE IF NOT EXISTS capsule_media_artifacts (
    id TEXT PRIMARY KEY,
    capsule_id TEXT NOT NULL REFERENCES capsules(id) ON DELETE CASCADE,
    owner_user_id TEXT NOT NULL,
    thread_id TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL CHECK (kind IN ('screenshot', 'recording')),
    media_type TEXT NOT NULL CHECK (media_type IN ('image/png', 'image/webp', 'video/webm')),
    caption TEXT NOT NULL DEFAULT '',
    url_path TEXT NOT NULL DEFAULT '',
    artifact_digest TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes > 0),
    duration_ms INTEGER NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    width INTEGER NOT NULL DEFAULT 0 CHECK (width >= 0),
    height INTEGER NOT NULL DEFAULT 0 CHECK (height >= 0),
    created_by TEXT NOT NULL CHECK (created_by IN ('agent', 'operator')),
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_capsule_media_capsule ON capsule_media_artifacts(capsule_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_capsule_media_digest ON capsule_media_artifacts(artifact_digest);

CREATE TRIGGER IF NOT EXISTS capsule_media_artifacts_owner_insert
BEFORE INSERT ON capsule_media_artifacts
WHEN EXISTS (SELECT 1 FROM capsules WHERE id = NEW.capsule_id)
    AND NEW.owner_user_id IS NOT (SELECT owner_user_id FROM capsules WHERE id = NEW.capsule_id)
BEGIN
    SELECT RAISE(ABORT, 'owner violation');
END;

CREATE TRIGGER IF NOT EXISTS capsule_media_artifacts_owner_immutable
BEFORE UPDATE OF owner_user_id ON capsule_media_artifacts
WHEN NEW.owner_user_id != OLD.owner_user_id
  AND NOT EXISTS (
      SELECT 1 FROM owner_transfers
      WHERE id = 1 AND from_user = OLD.owner_user_id AND to_user = NEW.owner_user_id
  )
BEGIN
    SELECT RAISE(ABORT, 'capsule_media_artifacts owner_user_id is immutable');
END;
