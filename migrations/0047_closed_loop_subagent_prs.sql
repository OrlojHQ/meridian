-- Closed-loop subagent pull requests (ADR 0070).
--
-- Tracks PR base/mergeability and bounded wake state on remote_ci_watches, and
-- deduplicates processed PR review/comment IDs in remote_ci_pr_feedback.
-- No review bodies, usernames, or tokens are stored here.

ALTER TABLE remote_ci_watches ADD COLUMN base_ref TEXT NOT NULL DEFAULT ''
    CHECK (length(base_ref) <= 256);
ALTER TABLE remote_ci_watches ADD COLUMN base_sha TEXT NOT NULL DEFAULT ''
    CHECK (length(base_sha) <= 128);
ALTER TABLE remote_ci_watches ADD COLUMN mergeable_state TEXT NOT NULL DEFAULT ''
    CHECK (length(mergeable_state) <= 32);
ALTER TABLE remote_ci_watches ADD COLUMN conflict_rework_base_sha TEXT NOT NULL DEFAULT ''
    CHECK (length(conflict_rework_base_sha) <= 128);
ALTER TABLE remote_ci_watches ADD COLUMN conflict_rework_count INTEGER NOT NULL DEFAULT 0
    CHECK (conflict_rework_count >= 0);
ALTER TABLE remote_ci_watches ADD COLUMN review_wake_count INTEGER NOT NULL DEFAULT 0
    CHECK (review_wake_count >= 0);
ALTER TABLE remote_ci_watches ADD COLUMN ci_lead_notified_head TEXT NOT NULL DEFAULT ''
    CHECK (length(ci_lead_notified_head) <= 128);
ALTER TABLE remote_ci_watches ADD COLUMN terminal_notified_state TEXT NOT NULL DEFAULT ''
    CHECK (terminal_notified_state IN ('', 'merged', 'closed'));

CREATE TABLE remote_ci_pr_feedback (
    capsule_id TEXT NOT NULL REFERENCES capsules(id) ON DELETE CASCADE,
    pull_number INTEGER NOT NULL CHECK (pull_number > 0),
    feedback_id TEXT NOT NULL CHECK (length(feedback_id) <= 128),
    outcome TEXT NOT NULL CHECK (outcome IN (
        'delivered', 'ignored_unauthorized', 'ignored_bot', 'ignored_limit'
    )),
    processed_at TEXT NOT NULL,
    PRIMARY KEY (capsule_id, pull_number, feedback_id)
);
