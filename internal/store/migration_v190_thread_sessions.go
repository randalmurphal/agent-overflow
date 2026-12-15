package store

// Migration v190 creates thread_sessions, the provider sessions a thread
// ran before its live one (thread_sessions.go). The live session stays on
// the thread row (provider, model, session_ref); a closed session is
// history only. A row holds the turns [first, end_turn), where first is
// the previous row's end_turn, or 0 for seq 0, so the ranges cannot
// overlap or leave a gap, and the live session starts at the last row's
// end_turn. Every existing thread has no row: one session, the live one.
// The migration only creates the empty table.
const threadSessionsMigrationVersion = 190

const threadSessionsV190SQL = `
CREATE TABLE thread_sessions (
    thread_id        TEXT    NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
    seq              INTEGER NOT NULL CHECK(seq >= 0),
    provider         TEXT    NOT NULL CHECK(length(trim(provider)) > 0),
    model            TEXT    NOT NULL,
    session_ref      TEXT    NOT NULL,
    end_turn         INTEGER NOT NULL CHECK(end_turn > 0),
    ended_at         INTEGER NOT NULL,
    boundary_item_id TEXT    NOT NULL CHECK(length(boundary_item_id) > 0),
    PRIMARY KEY (thread_id, seq)
) WITHOUT ROWID;
`
