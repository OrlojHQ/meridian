-- A Capsule whose provider runtime expired or was removed outside Meridian
-- fails with failure_code 'runtime_gone' (ADR 0079). The code is stored, not
-- derived from the failure text, so the retry path and every client read one
-- field. SQLite cannot ALTER a CHECK that was added with ADD COLUMN, so the
-- capsules table statement is rewritten in place, as 0032 did. Columns,
-- indexes, and triggers stay as they are.

PRAGMA writable_schema = ON;

UPDATE sqlite_master
SET sql = replace(
    sql,
    'CHECK (failure_code IN ('''', ''registry_unreachable'', ''auth_required'', ''image_not_found'', ''repository_access''))',
    'CHECK (failure_code IN ('''', ''registry_unreachable'', ''auth_required'', ''image_not_found'', ''repository_access'', ''runtime_gone''))'
)
WHERE type = 'table' AND name = 'capsules';

PRAGMA writable_schema = RESET;

-- Editing sqlite_master does not change the schema cookie, so another open
-- connection could keep the old CHECK. Any DDL in the main schema bumps the
-- cookie, which makes every connection reload the widened definition.
CREATE TABLE capsule_runtime_gone_schema_bump(x INTEGER);
DROP TABLE capsule_runtime_gone_schema_bump;

-- Fail the migration if the check was not widened. A zero cannot be inserted.
CREATE TEMP TABLE capsule_runtime_gone_widened(ok INTEGER NOT NULL CHECK (ok = 1));
INSERT INTO capsule_runtime_gone_widened(ok)
SELECT CASE
    WHEN sql LIKE '%''runtime_gone''%' THEN 1
    ELSE 0
END
FROM sqlite_master
WHERE type = 'table' AND name = 'capsules';
DROP TABLE capsule_runtime_gone_widened;

-- Before this migration a Capsule whose runtime was deleted failed with the
-- raw reconciler text "provider resource <id> is deleted", and the retry path
-- refused it. Those Capsules get the code and a readable sentence, so they
-- can start fresh. The provider is not recorded, so the sentence does not
-- claim an idle expiry.
UPDATE capsules
SET failure_code = 'runtime_gone',
    failure = 'Capsule runtime was removed; workspace is no longer available.',
    resource_version = resource_version + 1
WHERE state = 'Failed'
  AND failure_code = ''
  AND failure LIKE 'provider resource % is deleted';
