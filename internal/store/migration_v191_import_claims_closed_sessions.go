package store

// Migration v191 makes a closed session's ref a claim an import cannot
// take, as a live or pending ref already is: the import-state triggers
// refuse a source session another thread ran and closed
// (thread_sessions.session_ref). A closed ref is history only, so no
// import may make it a thread's live session; several threads may hold
// the same closed ref (a pointer fork copies its source's closed
// sessions), and holding one is no conflict. The migration replaces the
// two triggers and writes no row.
const importClaimsClosedSessionsMigrationVersion = 191

const importClaimsClosedSessionsV191SQL = `
DROP TRIGGER thread_import_state_unique_source_insert;
DROP TRIGGER thread_import_state_unique_source_update;

CREATE TRIGGER thread_import_state_unique_source_insert
BEFORE INSERT ON thread_import_state
WHEN NOT EXISTS (
    SELECT 1 FROM thread_import_state AS own
     WHERE own.thread_id = NEW.thread_id
       AND own.provider = NEW.provider
       AND own.source_session_id = NEW.source_session_id
)
 AND (EXISTS (
    SELECT 1 FROM thread_import_state AS existing
     WHERE existing.provider = NEW.provider
       AND existing.source_session_id = NEW.source_session_id
       AND existing.thread_id <> NEW.thread_id
) OR EXISTS (
    SELECT 1 FROM threads AS existing
     WHERE existing.id <> NEW.thread_id
       AND CASE existing.provider
             WHEN 'claude-tui' THEN 'claude'
             ELSE existing.provider
           END = NEW.provider
       AND (existing.session_ref = NEW.source_session_id
            OR existing.pending_fork_session_ref = NEW.source_session_id)
) OR EXISTS (
    SELECT 1 FROM thread_sessions AS closed
     WHERE closed.thread_id <> NEW.thread_id
       AND CASE closed.provider
             WHEN 'claude-tui' THEN 'claude'
             ELSE closed.provider
           END = NEW.provider
       AND closed.session_ref = NEW.source_session_id
))
BEGIN
    SELECT RAISE(ABORT, 'provider session is already claimed by another thread');
END;

CREATE TRIGGER thread_import_state_unique_source_update
BEFORE UPDATE OF provider, source_session_id ON thread_import_state
WHEN (OLD.provider <> NEW.provider OR OLD.source_session_id <> NEW.source_session_id)
 AND (EXISTS (
    SELECT 1 FROM thread_import_state AS existing
     WHERE existing.provider = NEW.provider
       AND existing.source_session_id = NEW.source_session_id
       AND existing.thread_id <> NEW.thread_id
) OR EXISTS (
    SELECT 1 FROM threads AS existing
     WHERE existing.id <> NEW.thread_id
       AND CASE existing.provider
             WHEN 'claude-tui' THEN 'claude'
             ELSE existing.provider
           END = NEW.provider
       AND (existing.session_ref = NEW.source_session_id
            OR existing.pending_fork_session_ref = NEW.source_session_id)
) OR EXISTS (
    SELECT 1 FROM thread_sessions AS closed
     WHERE closed.thread_id <> NEW.thread_id
       AND CASE closed.provider
             WHEN 'claude-tui' THEN 'claude'
             ELSE closed.provider
           END = NEW.provider
       AND closed.session_ref = NEW.source_session_id
))
BEGIN
    SELECT RAISE(ABORT, 'provider session is already claimed by another thread');
END;
`
