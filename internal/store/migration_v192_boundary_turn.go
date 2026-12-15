package store

// Migration v192 keeps a closed session's boundary turn, its end_turn-1,
// as a switch leaves it: it is never a provider turn. It holds system rows
// only (the divider and the brief), no user or assistant row and no turns
// row, so nothing is tallied to it. The writers that file by turn read
// LiveTurnIndex and NextTurnIndex, which never name a boundary turn; the
// triggers refuse a writer that does. A thread with no closed session
// probes an empty range of thread_sessions.
const boundaryTurnMigrationVersion = 192

const boundaryTurnV192SQL = `
CREATE TRIGGER trg_items_boundary_turn_insert
BEFORE INSERT ON items
WHEN NEW.role <> 'system' AND EXISTS (
    SELECT 1 FROM thread_sessions AS s
     WHERE s.thread_id = NEW.thread_id AND s.end_turn - 1 = NEW.turn_index)
BEGIN
    SELECT RAISE(ABORT, 'boundary turn holds no user or assistant row');
END;

CREATE TRIGGER trg_items_boundary_turn_update
BEFORE UPDATE OF turn_index, role ON items
WHEN NEW.role <> 'system' AND EXISTS (
    SELECT 1 FROM thread_sessions AS s
     WHERE s.thread_id = NEW.thread_id AND s.end_turn - 1 = NEW.turn_index)
BEGIN
    SELECT RAISE(ABORT, 'boundary turn holds no user or assistant row');
END;

CREATE TRIGGER trg_turns_boundary_turn_insert
BEFORE INSERT ON turns
WHEN EXISTS (
    SELECT 1 FROM thread_sessions AS s
     WHERE s.thread_id = NEW.thread_id AND s.end_turn - 1 = NEW.turn_index)
BEGIN
    SELECT RAISE(ABORT, 'boundary turn is not a provider turn');
END;
`
