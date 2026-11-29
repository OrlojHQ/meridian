-- Track pull request lifecycle state (open, draft, merged, closed) on
-- remote_ci_watches so subagent and Delivery PR badges reflect merges and
-- follow-up commits.

ALTER TABLE remote_ci_watches ADD COLUMN pull_state TEXT NOT NULL DEFAULT 'open'
    CHECK (pull_state IN ('open', 'draft', 'merged', 'closed'));
