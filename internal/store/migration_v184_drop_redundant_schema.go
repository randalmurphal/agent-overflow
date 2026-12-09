package store

// Migration v184 drops schema nothing reads or writes.
//
// Four indexes repeat a UNIQUE constraint's index or another index's
// leading columns (TestNoIndexIsAPrefixOfAnother):
// idx_import_history_items_timeline and turns_thread_index repeat their
// table's UNIQUE index, idx_proposed_plans_thread_version repeats
// UNIQUE(thread_id, version), and idx_thread_groups_project is the prefix of
// idx_thread_groups_project_name.
//
// The payload_snapshot* tables were emptied by v120 and have no reader;
// children go before the parent their RESTRICT key names. Dropping them
// drops their indexes.
//
// projects.workflow_queue_paused and workflow_concurrency (v32) lost their
// last reader with the work queue; remote_url and root_commit (v83) were
// cleared and retired by v141. Each CHECK names only its own column, so
// DROP COLUMN removes it in place without rebuilding projects.
const redundantSchemaDropV184SQL = `
DROP INDEX idx_import_history_items_timeline;
DROP INDEX turns_thread_index;
DROP INDEX idx_proposed_plans_thread_version;
DROP INDEX idx_thread_groups_project;
DROP TABLE payload_snapshot_refs;
DROP TABLE payload_snapshot_chunks;
DROP TABLE payload_snapshot_edits;
DROP TABLE payload_snapshots;
ALTER TABLE projects DROP COLUMN workflow_queue_paused;
ALTER TABLE projects DROP COLUMN workflow_concurrency;
ALTER TABLE projects DROP COLUMN remote_url;
ALTER TABLE projects DROP COLUMN root_commit;
`

const redundantSchemaDropMigrationVersion = 184
