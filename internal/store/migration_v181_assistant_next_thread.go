package store

// Migration v181 adds agents.next_thread_id: the thread New Thread, Same
// Assistant opened for the assistant and the person has not sent in yet.
// The assistant stays on its current thread until that first send, which
// hands it off to this one and clears the column in the handoff's
// transaction. At most one per assistant, and a thread is the next thread
// of at most one (idx_agents_next_thread); deleting the thread clears it.
const assistantNextThreadV181SQL = `
ALTER TABLE agents ADD COLUMN next_thread_id TEXT REFERENCES threads(id) ON DELETE SET NULL;
CREATE UNIQUE INDEX idx_agents_next_thread ON agents(next_thread_id) WHERE next_thread_id IS NOT NULL;
`

const assistantNextThreadMigrationVersion = 181
