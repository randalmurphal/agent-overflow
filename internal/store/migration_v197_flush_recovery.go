package store

// A deferred write keeps each member until the echo persists the user row.
// An empty dispatch_item_id denotes waiting work.
const flushRecoveryMigrationVersion = 197

const flushRecoveryV197SQL = `
ALTER TABLE flush_queue_items ADD COLUMN dispatch_item_id TEXT NOT NULL DEFAULT '';
ALTER TABLE thread_drafts ADD COLUMN unconfirmed_send INTEGER NOT NULL DEFAULT 0 CHECK (unconfirmed_send IN (0,1));
`
