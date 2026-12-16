package store

// Migration v195 records when a session's opening was taken.
//
// thread_sessions.opening_turn is the turn of the message that carried the
// opening block of the session that the switch closing this row started,
// written once when its provider accepted that message
// (MarkSessionOpeningTaken). NULL means no accepted message carried it, so
// the next one does. A cut at or before the turn clears it in the cut's
// transaction, and a fork keeps it only with that turn whole. Every
// existing row is NULL: no released version starts a next session, so no
// opening was sent.
const sessionOpeningTurnMigrationVersion = 195

const sessionOpeningTurnV195SQL = `
ALTER TABLE thread_sessions ADD COLUMN opening_turn INTEGER CHECK (opening_turn IS NULL OR opening_turn >= end_turn);
`
