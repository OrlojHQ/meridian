-- Performance indexes for hot remote CI polling and latest-watch lookups.
CREATE INDEX IF NOT EXISTS remote_ci_watches_capsule_latest
    ON remote_ci_watches(capsule_id, created_at DESC)
    WHERE superseded = 0;

CREATE INDEX IF NOT EXISTS remote_ci_watches_due_active
    ON remote_ci_watches(next_poll_at)
    WHERE superseded = 0 AND next_poll_at <> '';
