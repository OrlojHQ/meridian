-- Per-project opt-in for the in-Capsule lazy npx MCP wrapper (ADR 0076).
-- Off by default, including for Projects saved before this column.

ALTER TABLE projects ADD COLUMN lazy_npx_mcp INTEGER NOT NULL DEFAULT 0
    CHECK (lazy_npx_mcp IN (0, 1));
