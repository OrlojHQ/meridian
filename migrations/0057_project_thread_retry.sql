-- Match RetryCapsule: only failed workspace preparation can be retried.
-- Promotion and the immutable identity of the reserved resources are unchanged.
DROP TRIGGER project_thread_intents_lifecycle;
CREATE TRIGGER project_thread_intents_lifecycle
BEFORE UPDATE OF state ON project_thread_intents
WHEN NOT (
    OLD.state = NEW.state OR
    (OLD.state = 'provisioning' AND NEW.state IN ('ready', 'failed')) OR
    (OLD.state = 'failed' AND NEW.state = 'provisioning'
        AND OLD.failure_code IN ('capsule_failed', 'repository_access'))
)
BEGIN
    SELECT RAISE(ABORT, 'invalid Project Thread intent lifecycle transition');
END;
