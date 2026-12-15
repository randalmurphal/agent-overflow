package store

// Migration v193 records what each session spent.
//
// Each usage row, settled or pending, is stamped with the session that
// spent it: session_seq is the seq of the thread's session that holds the
// row's turn, which the writer resolves for the turn (UsageAttributionForTurn)
// and the insert binds. A row keeps its stamp when a revert deletes its
// turn. Every existing row is 0,
// which is true: no thread has a closed session before this version.
//
// A closed session keeps the provider's own figure for its provider
// thread (cost_usd_micros, cost_source 'provider-estimate'), moved from
// provider_thread_cost when the session closes. An empty cost_source
// means the session closed with no figure.
const sessionSpendMigrationVersion = 193

const sessionSpendV193SQL = `
ALTER TABLE usage_ledger ADD COLUMN session_seq INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_pending ADD COLUMN session_seq INTEGER NOT NULL DEFAULT 0;
ALTER TABLE thread_sessions ADD COLUMN cost_usd_micros INTEGER NOT NULL DEFAULT 0;
ALTER TABLE thread_sessions ADD COLUMN cost_source TEXT NOT NULL DEFAULT '';

DROP VIEW usage_records;
CREATE VIEW usage_records AS
    SELECT created_at, thread_id, project_id, work_item_id, turn_id, provider, model,
           input_tokens, output_tokens, cache_read_input_tokens,
           cache_creation_input_tokens, reasoning_output_tokens, cost_usd, cost_source,
           0 AS pending, session_seq
    FROM usage_ledger
    UNION ALL
    SELECT created_at, thread_id, project_id, work_item_id, turn_id, provider, model,
           input_tokens, output_tokens, cache_read_input_tokens,
           cache_creation_input_tokens, reasoning_output_tokens, 0 AS cost_usd,
           'pending' AS cost_source, 1 AS pending, session_seq
    FROM usage_pending;
`
