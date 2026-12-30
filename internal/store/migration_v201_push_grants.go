package store

// Migration v201: replace BYO-Firebase push_sender and device-only push_tokens
// with session-bound E2EE push_grants plus a persistent monotonic push_revision
// counter for out-of-order tray reconciliation on phones.
const pushGrantsV201SQL = `
DROP TABLE IF EXISTS push_sender;
DROP TABLE IF EXISTS push_tokens;

CREATE TABLE IF NOT EXISTS push_grants (
    device_id   TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    platform    TEXT NOT NULL,
    grant_id    TEXT NOT NULL,
    send_secret TEXT NOT NULL,
    enc_key     BLOB NOT NULL,
    updated_at  INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_push_grants_session ON push_grants(session_id);

CREATE TABLE IF NOT EXISTS push_revision (
    id  INTEGER PRIMARY KEY CHECK(id = 1),
    rev INTEGER NOT NULL DEFAULT 0
);

INSERT OR IGNORE INTO push_revision (id, rev) VALUES (1, 0);
`
