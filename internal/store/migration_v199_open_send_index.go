package store

// Migration v199 indexes the open sends that track no run by caller and
// target, oldest first: the Agents reads take one of each group as its row
// (openSendRowSQL) and a Stop takes them all (openSendGroupSQL). It rewrites
// no row.
const openSendIndexMigrationVersion = 199

const openSendIndexV199SQL = `
CREATE INDEX IF NOT EXISTS idx_thread_requests_open_send
    ON thread_requests(caller_thread_id, target_computer_id, target_thread_id, created_at, token)
 WHERE kind = 'send' AND lineage_only = 0 AND settled_at IS NULL AND run_token IS NULL AND target_thread_id <> '';
`
