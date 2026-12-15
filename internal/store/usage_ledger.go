package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Usage queries combine settled ledger rows with reported pending tokens.
//
// One row per (settled turn, model). Rows are written by triage on turn
// settlement and never updated or deleted; thread/project deletion leaves
// them in place so lifetime aggregates stay truthful (the table has no
// foreign keys by design — see migration v14). Values are per-turn deltas
// computed by the provider parsers; summing any slice of rows is safe.

// UsageLedgerRow is one model's share of one settled turn.
type UsageLedgerRow struct {
	// AccountingModel identifies pending snapshots consumed at settlement.
	// Model retains the provider's final spelling in the ledger.
	AccountingModel          string  `json:"-"`
	CreatedAt                int64   `json:"createdAt"`
	ThreadID                 string  `json:"threadId"`
	ProjectID                string  `json:"projectId"`
	WorkItemID               string  `json:"workItemId,omitempty"`
	TurnID                   string  `json:"turnId"`
	Provider                 string  `json:"provider"`
	Model                    string  `json:"model"`
	InputTokens              int     `json:"inputTokens"`
	OutputTokens             int     `json:"outputTokens"`
	CacheReadInputTokens     int     `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int     `json:"cacheCreationInputTokens"`
	ReasoningOutputTokens    int     `json:"reasoningOutputTokens"`
	CostUSD                  float64 `json:"costUsd"`
	// CostSource is 'wire' when CostUSD came from the provider (Claude
	// reports cost CLI-side) and 'none' when the row carries no
	// wire-reported per-turn cost (Codex turn reports and claudetui
	// synthesized results carry none). internal/usageledger prices 'none'
	// rows at query time from internal/usagecost by the row's UTC day;
	// rows whose model has no rate surface as UnpricedRows so a $ total
	// can be labeled "partial" instead of silently reading as complete.
	CostSource string `json:"costSource"`
	// Session is the session of the row's thread that holds the turn that
	// spent it (UsageAttributionForTurn); the insert stamps the row with its seq
	// (session_seq), so a row that lands after its session closed still
	// counts as that session's spend. A row of a thread must name a session
	// of that thread, and a row of no thread names none.
	Session UsageSession `json:"-"`
}

// usageLedgerInsertSQL inserts one settled usage row, stamped with its
// turn's session. Each row runs through the connection's statement cache.
var usageLedgerInsertSQL = `INSERT INTO usage_ledger (
        created_at, thread_id, project_id, work_item_id, turn_id, provider, model,
        input_tokens, output_tokens, cache_read_input_tokens,
        cache_creation_input_tokens, reasoning_output_tokens,
        cost_usd, cost_source, session_seq)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// AppendUsage inserts the rows in one transaction. Empty input is a no-op.
// Rows with an empty CostSource are stamped 'wire' when CostUSD > 0 and
// 'none' otherwise.
func (s *Store) AppendUsage(rows []UsageLedgerRow) (err error) {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: usage append begin: %w", err)
	}
	defer rollbackUsageTx(tx, &err)

	if err := appendUsageTx(tx, rows); err != nil {
		return err
	}
	return tx.Commit()
}

// appendUsageTx is AppendUsage's body inside a caller-owned transaction,
// shared with the import batch writer so usage rows land in the same commit
// as the items they account for — and so the empty-CostSource defaulting
// rule has one implementation.
func appendUsageTx(tx *sql.Tx, rows []UsageLedgerRow) (err error) {
	for _, row := range rows {
		if err := validateUsageRow(row); err != nil {
			return err
		}
	}
	if len(rows) == 0 {
		return nil
	}
	for _, row := range rows {
		source := row.CostSource
		if source == "" {
			if row.CostUSD > 0 {
				source = "wire"
			} else {
				source = "none"
			}
		}
		if _, err := tx.Exec(usageLedgerInsertSQL,
			row.CreatedAt, row.ThreadID, row.ProjectID, row.WorkItemID, row.TurnID,
			row.Provider, row.Model,
			row.InputTokens, row.OutputTokens, row.CacheReadInputTokens,
			row.CacheCreationInputTokens, row.ReasoningOutputTokens,
			row.CostUSD, source, row.Session.seq,
		); err != nil {
			return fmt.Errorf("store: usage append insert: %w", err)
		}
	}
	return nil
}

// WorkItemUsage is the persisted token and wire-cost total for one workflow
// run. Token components remain separate so callers can explain the aggregate.
type WorkItemUsage struct {
	InputTokens              int64   `json:"inputTokens"`
	OutputTokens             int64   `json:"outputTokens"`
	CacheReadInputTokens     int64   `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int64   `json:"cacheCreationInputTokens"`
	ReasoningOutputTokens    int64   `json:"reasoningOutputTokens"`
	TotalTokens              int64   `json:"totalTokens"`
	CostUSD                  float64 `json:"costUsd"`
}

// QueryWorkItemUsage sums all ledger rows attributed to a work item. Missing
// items naturally return zero totals through COALESCE. An empty id is
// rejected: the empty string is the unattributed marker on every non-workflow row, so
// summing it would silently report the whole ledger as one item's spend.
func (s *Store) QueryWorkItemUsage(workItemID string) (WorkItemUsage, error) {
	if workItemID == "" {
		return WorkItemUsage{}, fmt.Errorf("store: query work item usage: empty work item id")
	}
	var usage WorkItemUsage
	err := s.reader().QueryRow(
		`SELECT
		 COALESCE(SUM(input_tokens), 0),
		 COALESCE(SUM(output_tokens), 0),
		 COALESCE(SUM(cache_read_input_tokens), 0),
		 COALESCE(SUM(cache_creation_input_tokens), 0),
		 COALESCE(SUM(reasoning_output_tokens), 0),
		 COALESCE(SUM(input_tokens + output_tokens + cache_read_input_tokens + cache_creation_input_tokens), 0),
		 COALESCE(SUM(CASE WHEN cost_source = 'wire' THEN cost_usd ELSE 0 END), 0)
		 FROM usage_records WHERE work_item_id = ?`, workItemID,
	).Scan(
		&usage.InputTokens, &usage.OutputTokens, &usage.CacheReadInputTokens,
		&usage.CacheCreationInputTokens, &usage.ReasoningOutputTokens,
		&usage.TotalTokens, &usage.CostUSD,
	)
	if err != nil {
		return WorkItemUsage{}, fmt.Errorf("store: query work item usage %s: %w", workItemID, err)
	}
	return usage, nil
}

// The two tree reads below narrow themselves with `workItemTreeCTE`
// (`work_item_tree.go`), the one definition of run-tree membership every
// whole-tree read in this package shares — the run map's rows and the budget
// check's dollars cannot describe different trees.
//
// Each is split into an exported method and a `sqlQueryer` half, so the run
// map's whole-tree read (`ReadWorkItemTree`) can run the very same statement
// inside its transaction: the dollars it shows and the runs it draws are then
// facts about one WAL snapshot rather than two.

// QueryWorkItemTreeUsage sums the ledger rows of a run and every run it called.
// A root with no children returns exactly what QueryWorkItemUsage does for it.
func (s *Store) QueryWorkItemTreeUsage(rootItemID string) (WorkItemUsage, error) {
	return queryWorkItemTreeUsage(s.reader(), rootItemID)
}

func queryWorkItemTreeUsage(q sqlQueryer, rootItemID string) (WorkItemUsage, error) {
	if rootItemID == "" {
		return WorkItemUsage{}, fmt.Errorf("store: query work item tree usage: empty work item id")
	}
	var usage WorkItemUsage
	err := q.QueryRow(
		workItemTreeCTE+`SELECT
		 COALESCE(SUM(input_tokens), 0),
		 COALESCE(SUM(output_tokens), 0),
		 COALESCE(SUM(cache_read_input_tokens), 0),
		 COALESCE(SUM(cache_creation_input_tokens), 0),
		 COALESCE(SUM(reasoning_output_tokens), 0),
		 COALESCE(SUM(input_tokens + output_tokens + cache_read_input_tokens + cache_creation_input_tokens), 0),
		 COALESCE(SUM(CASE WHEN cost_source = 'wire' THEN cost_usd ELSE 0 END), 0)
		 FROM usage_records WHERE work_item_id IN (SELECT id FROM tree)`, rootItemID,
	).Scan(
		&usage.InputTokens, &usage.OutputTokens, &usage.CacheReadInputTokens,
		&usage.CacheCreationInputTokens, &usage.ReasoningOutputTokens,
		&usage.TotalTokens, &usage.CostUSD,
	)
	if err != nil {
		return WorkItemUsage{}, fmt.Errorf("store: query work item tree usage %s: %w", rootItemID, err)
	}
	return usage, nil
}

// QueryWorkItemTreeUsageDetail is QueryWorkItemUsageDetail over a whole run
// tree: the model/cost-source groups a caller needs to price rows the wire
// reported no cost for.
func (s *Store) QueryWorkItemTreeUsageDetail(rootItemID string) ([]UsageDetailRow, error) {
	return queryWorkItemTreeUsageDetail(s.reader(), rootItemID)
}

func queryWorkItemTreeUsageDetail(q sqlQueryer, rootItemID string) (_ []UsageDetailRow, err error) {
	if rootItemID == "" {
		return nil, fmt.Errorf("store: query work item tree usage detail: empty work item id")
	}
	rows, err := q.Query(
		workItemTreeCTE+`SELECT model, cost_source, `+usageDayExpr+`,
		 SUM(input_tokens), SUM(output_tokens), SUM(cache_read_input_tokens),
		 SUM(cache_creation_input_tokens), SUM(reasoning_output_tokens),
		 SUM(cost_usd), COUNT(*)
		 FROM usage_records WHERE work_item_id IN (SELECT id FROM tree)
		 GROUP BY model, cost_source, `+usageDayExpr+` ORDER BY model, cost_source`, rootItemID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: query work item tree usage detail %s: %w", rootItemID, err)
	}
	defer closeRows(rows, "store: query work item tree usage detail", &err)
	result := make([]UsageDetailRow, 0)
	for rows.Next() {
		var detail UsageDetailRow
		if err := rows.Scan(
			&detail.Model, &detail.CostSource, &detail.Day,
			&detail.InputTokens, &detail.OutputTokens,
			&detail.CacheReadInputTokens, &detail.CacheCreationInputTokens,
			&detail.ReasoningOutputTokens, &detail.CostUSD, &detail.Rows,
		); err != nil {
			return nil, fmt.Errorf("store: query work item tree usage detail %s: scan: %w", rootItemID, err)
		}
		result = append(result, detail)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: query work item tree usage detail %s: iterate: %w", rootItemID, err)
	}
	return result, nil
}

// WorkItemCostGroup is one work item's (model, cost_source) group. The caller
// prices it: a row whose wire carried no cost (Codex) has tokens and no
// dollars, and this package owns no rate table.
type WorkItemCostGroup struct {
	WorkItemID string `json:"workItemId"`
	UsageDetailRow
}

// QueryWorkItemCosts returns every workflow item's ledger groups in a project,
// split by model and cost source so the caller can price the token-only ones.
// One query keeps overview loads constant-time in query count instead of
// issuing an aggregate per visible run; the split is what makes the answer
// truthful for a Codex-heavy run, whose `cost_usd` is zero in every row.
const queryWorkItemCostsSQL = `SELECT work_item_id, model, cost_source, ` + usageDayExpr + `,
	 SUM(input_tokens), SUM(output_tokens), SUM(cache_read_input_tokens),
	 SUM(cache_creation_input_tokens), SUM(reasoning_output_tokens),
	 SUM(cost_usd), COUNT(*)
	 FROM usage_records
	 WHERE project_id = ? AND work_item_id <> ''
	 GROUP BY work_item_id, model, cost_source, ` + usageDayExpr

func (s *Store) QueryWorkItemCosts(projectID string) (_ []WorkItemCostGroup, err error) {
	if projectID == "" {
		return nil, fmt.Errorf("store: query work item costs: empty project id")
	}
	rows, err := s.reader().Query(queryWorkItemCostsSQL, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: query work item costs for project %s: %w", projectID, err)
	}
	defer closeRows(rows, "store: query work item costs", &err)

	groups := make([]WorkItemCostGroup, 0, 16)
	for rows.Next() {
		var group WorkItemCostGroup
		if err := rows.Scan(
			&group.WorkItemID, &group.Model, &group.CostSource, &group.Day,
			&group.InputTokens, &group.OutputTokens,
			&group.CacheReadInputTokens, &group.CacheCreationInputTokens,
			&group.ReasoningOutputTokens, &group.CostUSD, &group.Rows,
		); err != nil {
			return nil, fmt.Errorf("store: query work item costs for project %s: scan: %w", projectID, err)
		}
		groups = append(groups, group)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: query work item costs for project %s: iterate: %w", projectID, err)
	}
	return groups, nil
}

// QueryWorkItemUsageDetail groups one work item's ledger rows by model and
// cost source. Callers use the cost_source='none' groups for query-time USD
// estimation while QueryWorkItemUsage remains the authoritative token and
// wire-cost aggregate.
func (s *Store) QueryWorkItemUsageDetail(workItemID string) (_ []UsageDetailRow, err error) {
	if workItemID == "" {
		return nil, fmt.Errorf("store: query work item usage detail: empty work item id")
	}
	rows, err := s.reader().Query(
		`SELECT model, cost_source, `+usageDayExpr+`,
		 SUM(input_tokens), SUM(output_tokens), SUM(cache_read_input_tokens),
		 SUM(cache_creation_input_tokens), SUM(reasoning_output_tokens),
		 SUM(cost_usd), COUNT(*)
		 FROM usage_records WHERE work_item_id = ?
		 GROUP BY model, cost_source, `+usageDayExpr+` ORDER BY model, cost_source`, workItemID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: query work item usage detail %s: %w", workItemID, err)
	}
	defer closeRows(rows, "store: query work item usage detail", &err)

	result := make([]UsageDetailRow, 0)
	for rows.Next() {
		var detail UsageDetailRow
		if err := rows.Scan(
			&detail.Model, &detail.CostSource, &detail.Day,
			&detail.InputTokens, &detail.OutputTokens,
			&detail.CacheReadInputTokens, &detail.CacheCreationInputTokens,
			&detail.ReasoningOutputTokens, &detail.CostUSD, &detail.Rows,
		); err != nil {
			return nil, fmt.Errorf("store: query work item usage detail %s: scan: %w", workItemID, err)
		}
		result = append(result, detail)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: query work item usage detail %s: iterate: %w", workItemID, err)
	}
	return result, nil
}

// UsageQuery filters and shapes an aggregation over the ledger.
type UsageQuery struct {
	// FromMillis / ToMillis bound created_at (inclusive / exclusive).
	// Zero means unbounded on that side.
	FromMillis int64 `json:"fromMillis"`
	ToMillis   int64 `json:"toMillis"`
	// Optional equality filters.
	ThreadID  string `json:"threadId"`
	ProjectID string `json:"projectId"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	// GroupBy selects the bucket dimension: "" (single lifetime bucket),
	// "day", "week", "month" (calendar buckets in the query's timezone),
	// or "model", "provider", "thread", "project".
	GroupBy string `json:"groupBy"`
	// TZOffsetMinutes shifts calendar bucketing east of UTC (e.g. -300
	// for EST). Only meaningful for day/week/month grouping; block math
	// and raw timestamps stay UTC. It is a SINGLE fixed offset applied
	// across the whole query range — DST transitions and rows recorded
	// under a different UTC offset than the caller's "now" are not
	// modeled, so a timestamp within ~1h of local midnight can land in
	// the adjacent calendar day/week/month from what its own wall clock
	// would have shown. Accepted tradeoff (per-row IANA tz bucketing
	// would need each row to know a timezone, not just an offset); it is
	// not a bug callers need to work around, just an edge case to expect.
	// GetUsageStats (app_usage.go) clamps this to [-840, 840] before use.
	TZOffsetMinutes int `json:"tzOffsetMinutes"`
}

// UsageBucket is one aggregated row of a usage query.
//
// QueryUsage alone only populates token totals and TurnCount — it has
// no rate table to price cost_source='none' rows, so CostUSD and
// UnpricedRows are left at their zero value on a raw QueryUsage result.
// GetUsageStats (app_usage.go) is the caller that merges QueryUsage's
// totals with QueryUsageDetail's per-model breakdown priced through
// internal/usagecost, producing the complete CostUSD / UnpricedRows
// pair callers should read.
type UsageBucket struct {
	// Bucket is the group key: a date ("2026-07-03"), a Sunday-start
	// week keyed by its start date ("2026-06-28"), month ("2026-07"),
	// model/provider/thread/project id, or "" for the lifetime bucket.
	Bucket                   string  `json:"bucket"`
	InputTokens              int64   `json:"inputTokens"`
	OutputTokens             int64   `json:"outputTokens"`
	CacheReadInputTokens     int64   `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int64   `json:"cacheCreationInputTokens"`
	ReasoningOutputTokens    int64   `json:"reasoningOutputTokens"`
	CostUSD                  float64 `json:"costUsd"`
	// TurnCount counts distinct settled turns in the bucket (a turn that
	// used several models is one turn). SessionCount counts distinct
	// threads — the usage modal reports "sessions", and a thread is the
	// user-facing session unit. UnpricedRows counts pending reports and rows
	// with no known price in the internal/usagecost rate table. When > 0 the
	// bucket's CostUSD is a lower bound, not a total. Set by
	// GetUsageStats, not by QueryUsage (see the struct doc above).
	TurnCount    int64 `json:"turnCount"`
	SessionCount int64 `json:"sessionCount"`
	UnpricedRows int64 `json:"unpricedRows"`
	// PendingRows counts reported token snapshots awaiting final accounting.
	PendingRows int64 `json:"pendingRows"`
	// CostSource names whose arithmetic produced CostUSD, and is empty on
	// every bucket priced the ordinary way (wire cost plus rate-table
	// estimates, possibly mixed). It is set only when a single PROVIDER
	// figure replaced that arithmetic wholesale — currently
	// `provider-estimate`, a Codex >= 0.148 thread total (see
	// `provider_thread_cost.go` and `app_usage.go`'s overlay). QueryUsage
	// never sets it; GetUsageStats does, like CostUSD and UnpricedRows.
	//
	// Empty is deliberately NOT a third value meaning "mixed": a reader that
	// wants to label the number only needs to know when it is somebody
	// else's, and inventing a label for the default would make every existing
	// surface owe an explanation it already gives (`≥` for a lower bound).
	CostSource string `json:"costSource"`
}

// usageDayExpr is the UTC day a row falls in, as Unix millis at midnight.
// Rates are dated by UTC day, so grouping on it keeps every row of a group
// priced at one rate.
const usageDayExpr = "(created_at / 86400000) * 86400000"

// UsageDetailRow is one (bucket, model, cost-source, UTC day) group of the
// ledger. QueryUsageDetail shares QueryUsage's filters and bucket
// expression, so every row's Bucket matches a Bucket already present in
// the corresponding QueryUsage call's result — GetUsageStats merges the
// two by that key rather than re-deriving bucket boundaries.
type UsageDetailRow struct {
	// Day is the group's UTC day start in Unix millis; internal/usagecost
	// prices the group at the rate in effect that day.
	Day                      int64  `json:"-"`
	Bucket                   string `json:"bucket"`
	Model                    string `json:"model"`
	CostSource               string `json:"costSource"`
	InputTokens              int64  `json:"inputTokens"`
	OutputTokens             int64  `json:"outputTokens"`
	CacheReadInputTokens     int64  `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int64  `json:"cacheCreationInputTokens"`
	ReasoningOutputTokens    int64  `json:"reasoningOutputTokens"`
	// CostUSD is SUM(cost_usd) for the group — meaningful only when
	// CostSource is 'wire'; 'none' groups carry 0 here and must be
	// priced from the token sums instead.
	CostUSD float64 `json:"costUsd"`
	// Rows is COUNT(*) for the group, used to attribute UnpricedRows
	// when a 'none' group's model has no entry in the rate table.
	Rows int64 `json:"rows"`
}

// usageBucketExpr returns the SQL expression producing the group key.
// Calendar buckets shift the epoch by the timezone offset before
// formatting so "today" matches the user's wall clock.
//
// tzOffsetMinutes is one fixed offset applied to every row in the
// query, not a per-row IANA timezone lookup. A DST transition (or a
// query spanning rows recorded under a different UTC offset than the
// caller's current "now") means a timestamp within ~1h of local
// midnight can bucket into the adjacent day/week/month rather than the
// one its own wall clock would show. This is an accepted tradeoff, not
// a bug — see the TZOffsetMinutes field doc on UsageQuery.
func usageBucketExpr(groupBy string, tzOffsetMinutes int) (string, error) {
	local := fmt.Sprintf("(created_at / 1000 + %d)", tzOffsetMinutes*60)
	switch groupBy {
	case "":
		return `''`, nil
	case "day":
		return fmt.Sprintf(`strftime('%%Y-%%m-%%d', %s, 'unixepoch')`, local), nil
	case "week":
		// Sunday-start weeks (product decision: every usage surface —
		// heatmap columns, the period selector's week boundary — starts
		// weeks on Sunday), keyed by the week's start DATE ("2026-06-28")
		// rather than a year+week-number pair. Subtracting the local
		// day-of-week (%w, 0=Sunday) lands every row on its week's
		// Sunday; a date key sidesteps the year-pairing pitfalls that a
		// week-number format has on year-straddling weeks entirely.
		return fmt.Sprintf(
			`date(%[1]s, 'unixepoch', '-' || strftime('%%w', %[1]s, 'unixepoch') || ' days')`,
			local), nil
	case "month":
		return fmt.Sprintf(`strftime('%%Y-%%m', %s, 'unixepoch')`, local), nil
	case "model":
		return "model", nil
	case "provider":
		return "provider", nil
	case "thread":
		return "thread_id", nil
	case "project":
		return "project_id", nil
	default:
		return "", fmt.Errorf(
			"store: usage query groupBy %q is not supported (expected \"\", day, week, month, model, provider, thread, or project)",
			groupBy)
	}
}

// usageWhereFilters builds the WHERE-clause fragments and bound args
// shared by QueryUsage and QueryUsageDetail. Both aggregate the same
// table under the same filter set, so a new filter field must apply to
// both — keep this the single place that translates UsageQuery into
// SQL predicates.
func usageWhereFilters(q UsageQuery) ([]string, []any) {
	where := make([]string, 0, 6)
	args := make([]any, 0, 6)
	appendFilter := func(clause string, value any, active bool) {
		if active {
			where = append(where, clause)
			args = append(args, value)
		}
	}
	appendFilter("created_at >= ?", q.FromMillis, q.FromMillis > 0)
	appendFilter("created_at < ?", q.ToMillis, q.ToMillis > 0)
	appendFilter("thread_id = ?", q.ThreadID, q.ThreadID != "")
	appendFilter("project_id = ?", q.ProjectID, q.ProjectID != "")
	appendFilter("provider = ?", q.Provider, q.Provider != "")
	appendFilter("model = ?", q.Model, q.Model != "")
	return where, args
}

// QueryUsage aggregates the ledger per the query into token totals and
// turn/session counts only. Buckets order by key ascending, so calendar
// groupings come back chronologically. CostUSD and UnpricedRows are
// left at their zero value here — GetUsageStats (app_usage.go) is the
// only caller that populates them, by merging in QueryUsageDetail's
// per-model breakdown priced through internal/usagecost. See the
// UsageBucket doc comment.
func (s *Store) QueryUsage(q UsageQuery) ([]UsageBucket, error) {
	return queryUsage(s.reader(), q)
}

func queryUsage(db sqlQueryer, q UsageQuery) (_ []UsageBucket, err error) {
	bucketExpr, err := usageBucketExpr(q.GroupBy, q.TZOffsetMinutes)
	if err != nil {
		return nil, err
	}
	where, args := usageWhereFilters(q)

	query := fmt.Sprintf(`SELECT %s AS bucket,
        SUM(input_tokens), SUM(output_tokens),
        SUM(cache_read_input_tokens), SUM(cache_creation_input_tokens),
        SUM(reasoning_output_tokens),
        COUNT(DISTINCT CASE WHEN pending = 0 AND turn_id <> '' THEN turn_id END),
        COUNT(DISTINCT CASE WHEN thread_id <> '' THEN thread_id END), SUM(pending)
        FROM usage_records`, bucketExpr)
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " GROUP BY bucket ORDER BY bucket ASC"

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: usage query: %w", err)
	}
	defer closeRows(rows, "store: usage query", &err)

	buckets := make([]UsageBucket, 0, 16)
	for rows.Next() {
		var b UsageBucket
		var bucket sql.NullString
		if err := rows.Scan(
			&bucket,
			&b.InputTokens, &b.OutputTokens,
			&b.CacheReadInputTokens, &b.CacheCreationInputTokens,
			&b.ReasoningOutputTokens,
			&b.TurnCount, &b.SessionCount, &b.PendingRows,
		); err != nil {
			return nil, fmt.Errorf("store: usage query scan: %w", err)
		}
		b.Bucket = bucket.String
		buckets = append(buckets, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: usage query rows: %w", err)
	}
	return buckets, nil
}

// QueryUsageDetail aggregates the ledger per the query like QueryUsage,
// but additionally splits each bucket by (model, cost_source). This is
// the granularity GetUsageStats needs to price cost_source='none' rows
// per model from internal/usagecost without re-deriving bucket
// boundaries — see UsageDetailRow.
func (s *Store) QueryUsageDetail(q UsageQuery) ([]UsageDetailRow, error) {
	return queryUsageDetail(s.reader(), q)
}

func queryUsageDetail(db sqlQueryer, q UsageQuery) (_ []UsageDetailRow, err error) {
	bucketExpr, err := usageBucketExpr(q.GroupBy, q.TZOffsetMinutes)
	if err != nil {
		return nil, err
	}
	where, args := usageWhereFilters(q)

	query := fmt.Sprintf(`SELECT %s AS bucket, model, cost_source, `+usageDayExpr+`,
        SUM(input_tokens), SUM(output_tokens),
        SUM(cache_read_input_tokens), SUM(cache_creation_input_tokens),
        SUM(reasoning_output_tokens), SUM(cost_usd), COUNT(*)
        FROM usage_records`, bucketExpr)
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " GROUP BY bucket, model, cost_source, " + usageDayExpr + " ORDER BY bucket ASC, model ASC"

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: usage detail query: %w", err)
	}
	return scanUsageDetailRows(rows)
}

// SessionUsageDetail is one group of a thread's usage: the rows stamped
// with session Seq, grouped like one ungrouped QueryUsageDetail bucket.
type SessionUsageDetail struct {
	Seq int
	UsageDetailRow
}

// ThreadSpend is what a thread's lifetime total is composed from, read in
// one snapshot: the provider's figures for those of its sessions that have
// one, and, when any does, its usage grouped by session.
type ThreadSpend struct {
	Figures []SessionFigure
	Usage   []SessionUsageDetail
}

// ReadThreadSpend reads threadID's lifetime spend, its figures and usage, in
// one snapshot, so a row that lands meanwhile counts in both or neither. A
// nonempty providerName keeps that provider's sessions and usage. With no
// figure there is nothing to compose, and the usage is not read.
func (s *Store) ReadThreadSpend(threadID, providerName string) (_ ThreadSpend, err error) {
	if threadID == "" {
		return ThreadSpend{}, errors.New("store: thread spend of no thread")
	}
	tx, err := s.reader().Begin()
	if err != nil {
		return ThreadSpend{}, fmt.Errorf("store: begin the spend read of %s: %w", threadID, err)
	}
	defer rollbackTx(tx, "store: thread spend", &err)
	figures, err := sessionFiguresQ(tx, threadID, providerName)
	if err != nil || len(figures) == 0 {
		return ThreadSpend{}, err
	}
	usage, err := sessionUsageQ(tx, threadID, providerName)
	if err != nil {
		return ThreadSpend{}, err
	}
	return ThreadSpend{Figures: figures, Usage: usage}, nil
}

// sessionUsageQ groups threadID's usage, of providerName's sessions when it
// is nonempty, by session like one ungrouped QueryUsageDetail bucket. It
// takes the transaction that read the figures, so both reads see one
// snapshot.
func sessionUsageQ(tx *sql.Tx, threadID, providerName string) (_ []SessionUsageDetail, err error) {
	where, args := usageWhereFilters(UsageQuery{ThreadID: threadID, Provider: providerName})
	rows, err := tx.Query(`SELECT session_seq, model, cost_source, `+usageDayExpr+`,
        SUM(input_tokens), SUM(output_tokens),
        SUM(cache_read_input_tokens), SUM(cache_creation_input_tokens),
        SUM(reasoning_output_tokens), SUM(cost_usd), COUNT(*)
        FROM usage_records WHERE `+strings.Join(where, " AND ")+`
        GROUP BY session_seq, model, cost_source, `+usageDayExpr+` ORDER BY session_seq, model`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: usage of the sessions of %s: %w", threadID, err)
	}
	defer closeRows(rows, "store: usage of the sessions", &err)
	var usage []SessionUsageDetail
	for rows.Next() {
		var d SessionUsageDetail
		if err := rows.Scan(&d.Seq, &d.Model, &d.CostSource, &d.Day,
			&d.InputTokens, &d.OutputTokens, &d.CacheReadInputTokens, &d.CacheCreationInputTokens,
			&d.ReasoningOutputTokens, &d.CostUSD, &d.Rows); err != nil {
			return nil, fmt.Errorf("store: scan the usage of the sessions of %s: %w", threadID, err)
		}
		usage = append(usage, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: usage of the sessions of %s: %w", threadID, err)
	}
	return usage, nil
}

func scanUsageDetailRows(rows *sql.Rows) (_ []UsageDetailRow, err error) {
	defer closeRows(rows, "store: usage detail query", &err)
	details := make([]UsageDetailRow, 0, 16)
	for rows.Next() {
		var d UsageDetailRow
		var bucket sql.NullString
		if err := rows.Scan(
			&bucket, &d.Model, &d.CostSource, &d.Day,
			&d.InputTokens, &d.OutputTokens,
			&d.CacheReadInputTokens, &d.CacheCreationInputTokens,
			&d.ReasoningOutputTokens, &d.CostUSD, &d.Rows,
		); err != nil {
			return nil, fmt.Errorf("store: usage detail scan: %w", err)
		}
		d.Bucket = bucket.String
		details = append(details, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: usage detail rows: %w", err)
	}
	return details, nil
}

// ReadUsageStats reads tokens and cost groups from the same SQLite snapshot.
// A final result can replace pending rows between two independent reads.
func (s *Store) ReadUsageStats(q UsageQuery) (buckets []UsageBucket, details []UsageDetailRow, err error) {
	tx, err := s.reader().Begin()
	if err != nil {
		return nil, nil, fmt.Errorf("store: usage snapshot begin: %w", err)
	}
	defer rollbackUsageTx(tx, &err)
	buckets, err = queryUsage(tx, q)
	if err != nil {
		return nil, nil, err
	}
	details, err = queryUsageDetail(tx, q)
	if err != nil {
		return nil, nil, err
	}
	return buckets, details, tx.Commit()
}

// validateUsageRow keeps invalid accounting out of every writer, including imports.
func validateUsageRow(row UsageLedgerRow) error {
	if err := validateUsageSession(row); err != nil {
		return err
	}
	for _, n := range usageTokens(row) {
		if n < 0 {
			return fmt.Errorf("store: usage tokens must be nonnegative")
		}
	}
	if row.CostUSD < 0 || math.IsNaN(row.CostUSD) || math.IsInf(row.CostUSD, 0) {
		return fmt.Errorf("store: usage cost must be finite and nonnegative")
	}
	if row.CostSource != "" && row.CostSource != "wire" && row.CostSource != "none" {
		return fmt.Errorf("store: invalid usage cost source %q", row.CostSource)
	}
	if row.CostSource == "none" && row.CostUSD != 0 {
		return fmt.Errorf("store: unpriced usage cannot carry cost")
	}
	return nil
}

// validateUsageSession refuses a row of a thread that names no session of
// that thread, and a row of no thread that names one.
func validateUsageSession(row UsageLedgerRow) error {
	if row.Session.threadID != row.ThreadID {
		return fmt.Errorf("store: a usage row of thread %q names a session of thread %q", row.ThreadID, row.Session.threadID)
	}
	return nil
}

// RecentUsageModels returns the distinct model spellings that recorded usage
// under any of providers at or after since (Unix milliseconds), as written:
// callers fold `[1m]` and dated spellings onto catalog slugs themselves.
func (s *Store) RecentUsageModels(providers []string, since int64) ([]string, error) {
	if len(providers) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(providers)+1)
	args = append(args, since)
	for _, p := range providers {
		args = append(args, p)
	}
	query := `SELECT DISTINCT model FROM usage_ledger
		WHERE created_at >= ? AND model <> '' AND provider IN (?` + strings.Repeat(",?", len(providers)-1) + `)`
	rows, err := s.reader().Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: recent usage models: %w", err)
	}
	var models []string
	for rows.Next() {
		var model string
		if err := rows.Scan(&model); err != nil {
			return nil, errors.Join(fmt.Errorf("store: scan recent usage model: %w", err), rows.Close())
		}
		models = append(models, model)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("store: recent usage models: %w", err)
	}
	return models, nil
}
