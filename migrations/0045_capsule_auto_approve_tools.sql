-- Per-owner toggle for auto-approving in-Capsule tool permission prompts (ADR 0068).
-- On by default, including for profiles saved before this column.

ALTER TABLE user_profiles ADD COLUMN capsule_auto_approve_tools INTEGER NOT NULL DEFAULT 1
    CHECK (capsule_auto_approve_tools IN (0, 1));
