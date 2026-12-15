package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// noCompletionSiblingSQL is the "this launch has not been settled yet" probe:
// no row in the same thread names it through `completion_of` except a
// parked stop, which is a pause and settles nothing (claude-wire.md §E6b).
// Twelve of the queries in this file ask exactly that question, and they
// used to spell it out twelve times.
//
// **The trailing `c.completion_of <> (empty)` term is redundant and
// load-bearing.** The
// correlated `c.completion_of = items.id` does not textually imply the WHERE
// clause of the partial `idx_items_completion_of`, and SQLite only uses a
// partial index when the query's predicates prove the index's predicate. Drop
// the term and every probe here falls back to scanning the thread's whole
// items slice — seconds per call on a large thread. It is a planner
// directive written as SQL, not a filter; see the partial-index qualification
// rule in internal/store/AGENTS.md, and TestCompletionSiblingProbesUseIndex
// in items_lifecycle_test.go, which fails the moment a plan stops using it.
//
// The OUTER row is referenced as `items.*`, so the fragment may only be
// spliced into a query whose outer table is literally `items` — the inner copy
// is aliased `c` precisely so those references stay unambiguous. This is the
// same alias hazard `subagentLaunchFilterFor` takes a mandatory alias for:
// unqualified `thread_id` / `id` inside the EXISTS would bind to the inner
// copy and make the probe vacuously true.
const noCompletionSiblingSQL = `NOT EXISTS (
	      SELECT 1 FROM items c
	       WHERE c.thread_id = items.thread_id
	         AND c.completion_of = items.id
	         AND c.completion_of <> ''
	         AND c.status <> 'parked'
	    )`

// noCompletionSiblingIndexedSQL is the same probe with the index named
// outright. The two COUNT queries use it because they already pin their outer
// scan with an `INDEXED BY`, and a query that has taken the plan out of the
// planner's hands on one table should not leave the other half to chance.
// Everything the comment above says applies here unchanged.
const noCompletionSiblingIndexedSQL = `NOT EXISTS (
	      SELECT 1 FROM items c INDEXED BY idx_items_completion_of
	       WHERE c.thread_id = items.thread_id
	         AND c.completion_of = items.id
	         AND c.completion_of <> ''
	         AND c.status <> 'parked'
	    )`

// liveBackgroundLaunchSQL is the top-level live background launch: a
// backgrounded `tool_call` still marked running, at the top level, that no
// session teardown has marked inactive. It is the row the flush queue waits
// on and a revert's cleanup marks inactive.
//
// The empty-`parent_id` term is the invariant-24 half — whether the tray SHOWS a nested
// background Bash and whether that Bash blocks the queue are different
// questions, and this fragment answers only the second. The terms are also
// kept textually in sync with the partial `idx_items_live_background`, which
// is what serves them.
//
// Since migration v74 the schema itself maintains the
// `live_background_active` half (background_settle_triggers.go): a launch
// is stamped inactive the moment a completion sibling exists, so this
// fragment's flag test now means "no session teardown AND no completion
// sibling" and the index behind it holds only genuinely live rows. Callers
// still pair it with an explicit no-sibling probe
// (noCompletionSiblingSQL) — that is the documented contract, it costs one
// covering-index seek, and it keeps a row written around the triggers from
// reading as live.
//
// The columns are UNQUALIFIED, so this fragment belongs in the OUTER WHERE
// clause of a query over `items` (or the UPDATE's target table) and nowhere
// else: spliced inside an EXISTS that joins a second copy of `items`, every
// term would bind to the inner copy instead.
const liveBackgroundLaunchSQL = `kind = 'tool_call'
	    AND status = 'running'
	    AND is_background = 1
	    AND parent_id = ''
	    AND COALESCE(json_extract(meta, '$.live_background_active'), 1) != 0`

func (s *Store) HasItems(threadID string) (bool, error) {
	var exists int
	if err := s.reader().QueryRow(
		`SELECT EXISTS(SELECT 1 FROM timeline_items WHERE thread_id = ? LIMIT 1)`,
		threadID,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("store: has items for thread %s: %w", threadID, err)
	}
	return exists != 0, nil
}

func (s *Store) HasRunningTopLevelForegroundToolCall(threadID string) (bool, error) {
	var exists int
	if err := s.reader().QueryRow(
		`SELECT EXISTS(
		    SELECT 1 FROM items
		     WHERE thread_id = ?
		       AND kind = 'tool_call'
		       AND status = 'running'
		       AND is_background = 0
		       AND parent_id = ''
		     LIMIT 1
		)`,
		threadID,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("store: has running top-level foreground tool call for thread %s: %w", threadID, err)
	}
	return exists != 0, nil
}

// HasQueueBlockingBackgroundToolCall reports whether a live top-level
// background launch other than a watch task (`meta.watch_task`, Claude's
// Monitor, claude-wire.md §E7) is still running. A watch observes; it
// never produces the result a queued user send could be waiting on, and a
// persistent watch runs until session end, so counting it would starve
// the flush queue for hours. Only the flush-queue drain uses this gate:
// the gates on ending the session count a watch
// (CountLiveRunningBackgroundToolCalls), because closing or restarting the
// session WOULD kill it.
func (s *Store) HasQueueBlockingBackgroundToolCall(threadID string) (bool, error) {
	var exists int
	if err := s.reader().QueryRow(
		`SELECT EXISTS(
		    SELECT 1 FROM items
		     WHERE thread_id = ?
		       AND `+liveBackgroundLaunchSQL+`
		       AND COALESCE(json_extract(meta, '$.watch_task'), 0) = 0
		       AND NOT EXISTS (
		         SELECT 1 FROM pending_background_task_terminals p
		          WHERE p.thread_id = items.thread_id
		            AND p.tool_use_id = items.id
		       )
		       AND `+noCompletionSiblingSQL+`
		     LIMIT 1
		)`,
		threadID,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("store: has queue-blocking background tool call for thread %s: %w", threadID, err)
	}
	return exists != 0, nil
}

// countLiveBackgroundLaunchesSQL counts a thread's live background
// launches at every depth, through idx_items_running_bg_tool_calls, whose
// terms it spells out so the planner can prove the index.
const countLiveBackgroundLaunchesSQL = `SELECT COUNT(*)
   FROM items INDEXED BY idx_items_running_bg_tool_calls
  WHERE thread_id = ?
    AND kind = 'tool_call'
    AND status = 'running'
    AND is_background = 1
    AND COALESCE(json_extract(meta, '$.live_background_active'), 1) != 0
    AND ` + noCompletionSiblingIndexedSQL

// CountLiveRunningBackgroundToolCalls counts the live background launches
// a session stop kills: every depth, since a background launch inside an
// agent owns its own rows and outlives the agent's end (agent_rows.go). It
// is the store's half of the count every gate on ending a session reads
// (App.countRunningBackgroundTasks). A launch stays `running` after it
// leaves the live set (a revert's cleanup, a parked run a resume retired, a
// Codex child that ended), so a reader that leaves out the flag counts
// work that is gone. The flush queue keeps its top-level gate.
func (s *Store) CountLiveRunningBackgroundToolCalls(threadID string) (int, error) {
	var count int
	if err := s.reader().QueryRow(countLiveBackgroundLaunchesSQL, threadID).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count live running background tool calls for thread %s: %w", threadID, err)
	}
	return count, nil
}

// runningAgentModelSQL extracts the model stamped on a running agent launch
// or resume carrier: the child's own reported subagent_model, else the
// resolved requested_model stamped at launch. Ordinary tool calls (Bash,
// Monitor, etc.) carry neither stamp and drop out without a tool-name list.
const runningAgentModelSQL = `COALESCE(
	NULLIF(trim(json_extract(items.meta, '$.subagent_model')), ''),
	NULLIF(trim(json_extract(items.meta, '$.requested_model')), '')
)`

// isRunningAgentLaunchSQL identifies an agent launch row (Agent/Task, forked
// Skill, or SendMessage resume carrier) structurally by tool name, local_agent
// or resume identity, subagent_launch flag, or model stamps, so background Bash,
// Monitor, and inline Skill rows never match even before a model stamp lands.
const isRunningAgentLaunchSQL = `(
	trim(items.tool_name) IN ('Agent', 'Task')
	OR COALESCE(json_extract(items.meta, '$.subagent_launch'), 0) = 1
	OR json_extract(items.meta, '$.task_type') = 'local_agent'
	OR NULLIF(trim(json_extract(items.meta, '$.transcript_root_id')), '') IS NOT NULL
	OR NULLIF(trim(json_extract(items.meta, '$.resumes_tool_use_id')), '') IS NOT NULL
	OR json_type(items.meta, '$.skillFork') = 'object'
	OR ` + runningAgentModelSQL + ` IS NOT NULL
)`

// runningBackgroundAgentStatusSQL selects one row per live, non-parked
// background agent launch for ?1 through idx_items_running_bg_tool_calls,
// projecting its stamped model (or empty string when not yet stamped).
var runningBackgroundAgentStatusSQL = `SELECT COALESCE(` + runningAgentModelSQL + `, '')
   FROM items INDEXED BY idx_items_running_bg_tool_calls
  WHERE items.thread_id = ?1
    AND items.kind = 'tool_call'
    AND items.status = 'running'
    AND items.is_background = 1
    AND COALESCE(json_extract(items.meta, '$.live_background_active'), 1) != 0
    AND ` + isRunningAgentLaunchSQL + `
    AND ` + noCompletionSiblingIndexedSQL + `
    AND NOT ` + launchCurrentlyParkedSQL

// runningNestedForegroundAgentModelsSQL selects stamped models of running
// nested foreground agent launches for ?1 (for example, a synchronous child
// spawned by a live background agent after the parent turn closed).
const runningNestedForegroundAgentModelsSQL = `SELECT ` + runningAgentModelSQL + `
   FROM items INDEXED BY idx_items_running_nested_fg_tool_calls
  WHERE items.thread_id = ?1
    AND items.kind = 'tool_call'
    AND items.status = 'running'
    AND items.is_background = 0
    AND items.parent_id <> ''
    AND ` + runningAgentModelSQL + ` IS NOT NULL`

// runningAgentModelsSQL selects models of currently running foreground (top-
// level and nested) and non-parked background agent launches for ?1 through
// their three partial indexes.
var runningAgentModelsSQL = `SELECT ` + runningAgentModelSQL + `
   FROM items INDEXED BY idx_items_running_fg_tool_calls
  WHERE items.thread_id = ?1
    AND items.kind = 'tool_call'
    AND items.status = 'running'
    AND items.is_background = 0
    AND items.parent_id = ''
    AND ` + runningAgentModelSQL + ` IS NOT NULL
 UNION ALL
 ` + runningNestedForegroundAgentModelsSQL + `
 UNION ALL
 SELECT ` + runningAgentModelSQL + `
   FROM items INDEXED BY idx_items_running_bg_tool_calls
  WHERE items.thread_id = ?1
    AND items.kind = 'tool_call'
    AND items.status = 'running'
    AND items.is_background = 1
    AND COALESCE(json_extract(items.meta, '$.live_background_active'), 1) != 0
    AND ` + runningAgentModelSQL + ` IS NOT NULL
    AND ` + noCompletionSiblingIndexedSQL + `
    AND NOT ` + launchCurrentlyParkedSQL

// RunningBackgroundAgentStatus reports whether threadID has at least one live,
// non-parked background agent launch (even before a model stamp arrives) and
// returns every non-empty stamped model among them.
func (s *Store) RunningBackgroundAgentStatus(threadID string) (bool, []string, error) {
	rows, err := s.reader().Query(runningBackgroundAgentStatusSQL, threadID)
	if err != nil {
		return false, nil, fmt.Errorf("store: running background agent status for thread %s: %w", threadID, err)
	}
	hasActive := false
	var models []string
	for rows.Next() {
		var model string
		if err := rows.Scan(&model); err != nil {
			return false, nil, errors.Join(fmt.Errorf("store: scan running background agent status for thread %s: %w", threadID, err), rows.Close())
		}
		hasActive = true
		if model != "" {
			models = append(models, model)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, nil, fmt.Errorf("store: iterate running background agent status for thread %s: %w", threadID, err)
	}
	return hasActive, models, nil
}

// RunningNestedForegroundAgentModels returns the stamped models of running
// nested foreground agent launches on threadID.
func (s *Store) RunningNestedForegroundAgentModels(threadID string) ([]string, error) {
	return s.scanRunningAgentModels(runningNestedForegroundAgentModelsSQL, threadID)
}

// RunningAgentModels returns the stamped models of every currently running
// foreground and non-parked background agent launch on threadID.
func (s *Store) RunningAgentModels(threadID string) ([]string, error) {
	return s.scanRunningAgentModels(runningAgentModelsSQL, threadID)
}

func (s *Store) scanRunningAgentModels(query, threadID string) ([]string, error) {
	rows, err := s.reader().Query(query, threadID)
	if err != nil {
		return nil, fmt.Errorf("store: running agent models for thread %s: %w", threadID, err)
	}
	var models []string
	for rows.Next() {
		var model string
		if err := rows.Scan(&model); err != nil {
			return nil, errors.Join(fmt.Errorf("store: scan running agent model for thread %s: %w", threadID, err), rows.Close())
		}
		models = append(models, model)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("store: iterate running agent models for thread %s: %w", threadID, err)
	}
	return models, nil
}

// MarkLiveBackgroundToolCallsInactive hides top-level running background
// tool_call rows whose owning provider session was intentionally closed.
// The rows are no longer live once the provider process group is gone, and
// the tray must stop advertising them as running. The launch row keeps its
// lifecycle status; terminal states belong to completion siblings.
//
// This writer covers the case the v74 triggers cannot: a teardown settles a
// launch that has NO completion sibling and never will, so there is no
// insert for a trigger to fire on. It is deliberately siblingless-only
// (noCompletionSiblingSQL) — a launch that already has one is already
// stamped, and re-stamping it would only move `updated_at`.
//
// Its one caller (markConfirmedBackgroundTasksInactiveAfterProviderCleanup)
// truncates the thread's conversation immediately afterwards, which is what
// makes "marked inactive, then acquires a completion" unreachable in the
// app — see the predicate note on ListLiveBackgroundTasks.
func (s *Store) MarkLiveBackgroundToolCallsInactive(threadID string, updatedAt int64) (int64, error) {
	var count int64
	err := s.bulkWriteItems(threadID, "mark live background tool calls inactive", func(tx *sql.Tx, w *cardWrite) error {
		rows, err := tx.Query(
			`UPDATE items
			    SET meta = json_set(
			          CASE WHEN json_valid(meta) THEN meta ELSE '{}' END,
			          '$.live_background_active',
			          json('false')
			        ),
			        updated_at = ?
			  WHERE thread_id = ?
			    AND `+liveBackgroundLaunchSQL+`
			    AND `+noCompletionSiblingSQL+`
			RETURNING `+subagentRowColumns(""),
			updatedAt,
			threadID,
		)
		if err != nil {
			return fmt.Errorf("store: mark live background tool calls inactive for thread %s: %w", threadID, err)
		}
		var marked []subagentRow
		for rows.Next() {
			row, err := scanSubagentRow(rows)
			if err != nil {
				return errors.Join(fmt.Errorf("store: scan inactive background tool call in %s: %w", threadID, err), rows.Close())
			}
			marked = append(marked, row)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("store: iterate inactive background tool calls for thread %s: %w", threadID, err)
		}
		// Each launch ran until this write: the cards it kept live read
		// their chain again, and what they leave reaches its stamps now.
		for _, row := range marked {
			old := row
			old.inactive = false
			if err := w.updated(old, row); err != nil {
				return err
			}
		}
		count = int64(len(marked))
		return w.finish()
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// ForceCloseRunningToolCallsInTurn flips every status=running +
// is_background=0 tool_call row in (threadID, turnIndex) to
// status=errored with the caller-provided summary. The UPDATEs and the
// thread's updated_at bump all run inside a single transaction so an
// N-orphan force-close pays one fsync (WAL commit) instead of N.
//
// Returns the flipped rows (with status/summary/updated_at already
// reflecting the post-write state) so the caller can fan out one
// `provider:item_event` upsert per row — the store handles the write, the
// caller handles the emit, matching the existing persistItem
// contract.
//
// summarise is called with the row's prior summary so callers can
// preserve idempotency of their suffix convention (the force-close
// summariser returns the same string when the suffix is already
// present). updatedAt is stamped on every flipped row.
//
// Backgrounded tool_call rows (is_background=1) are exempt, since they
// outlive the turn per invariant 24, and so is every row a background
// agent owns (agent_rows.go), which its agent's end settles. Rows in
// other statuses (streaming text/thinking, already-settled tool_calls)
// are left alone: this accessor is the narrow force-close path, not the
// broader flip-everything-to-errored path owned by
// flipTurnItemsErrored.
func (s *Store) ForceCloseRunningToolCallsInTurn(
	threadID string,
	turnIndex int,
	summarise func(string) string,
	updatedAt int64,
) ([]Item, error) {
	var flipped []Item
	err := s.bulkWriteItems(threadID, "force-close", func(tx *sql.Tx, w *cardWrite) error {
		var err error
		flipped, err = forceCloseRunningToolCallsTx(tx, w, turnIndex, summarise, updatedAt)
		return err
	})
	if err != nil {
		return nil, err
	}
	return flipped, nil
}

func forceCloseRunningToolCallsTx(tx *sql.Tx, w *cardWrite, turnIndex int, summarise func(string) string, updatedAt int64) ([]Item, error) {
	threadID := w.threadID
	rows, err := tx.Query(
		`SELECT `+itemColumnsSansPayload+`
		   FROM items`+servedItemJoin+`
		  WHERE items.thread_id = ?
		    AND items.turn_index = `+boundInt+`
		    AND items.kind = 'tool_call'
		    AND items.status = 'running'
		    AND items.is_background = 0
		 ORDER BY items.item_index`,
		threadID, turnIndex,
	)
	if err != nil {
		return nil, fmt.Errorf("store: force-close select for thread %s turn %d: %w", threadID, turnIndex, err)
	}

	var flipped []Item
	for rows.Next() {
		it, err := scanItemRowSansPayload(rows)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("store: force-close scan: %w", err), rows.Close())
		}
		flipped = append(flipped, it)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Join(fmt.Errorf("store: force-close rows err: %w", err), rows.Close())
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: force-close close rows: %w", err)
	}

	// A row an agent owns outlives the turn that wrote it: the agent's
	// end settles it (UpsertAgentEnd).
	flipped, err = withoutAgentOwned(tx, threadID, flipped, func(it Item) string { return it.ParentID })
	if err != nil {
		return nil, fmt.Errorf("store: force-close ownership for thread %s turn %d: %w", threadID, turnIndex, err)
	}
	if len(flipped) == 0 {
		return nil, nil
	}

	// A flipped agent child's summary can move its launch's card; the
	// force-close carries no card and recomputes those chains.
	for i := range flipped {
		old := subagentRowOf(flipped[i])
		flipped[i].Status = "errored"
		flipped[i].Summary = summarise(flipped[i].Summary)
		flipped[i].UpdatedAt = updatedAt
		row := old
		row.status, row.summary = flipped[i].Status, flipped[i].Summary
		if err := w.updated(old, row); err != nil {
			return nil, err
		}

		if _, err := tx.Exec(
			`UPDATE items
			    SET status = ?, summary = ?, updated_at = ?
			  WHERE thread_id = ? AND id = ?`,
			flipped[i].Status, flipped[i].Summary, flipped[i].UpdatedAt,
			flipped[i].ThreadID, flipped[i].ID,
		); err != nil {
			return nil, fmt.Errorf("store: force-close update %s: %w", flipped[i].ID, err)
		}
	}
	if err := w.finish(); err != nil {
		return nil, err
	}
	for i := range flipped {
		// Selected before the UPDATE, emitted after it: re-read the
		// trigger-assigned revision (readItemRevTx).
		rev, err := readItemRevTx(tx, flipped[i].ThreadID, flipped[i].ID)
		if err != nil {
			return nil, err
		}
		flipped[i].Rev = rev
	}

	// Thread activity is bumped at the turn-settle path (via
	// MarkThreadActivity in triage), not here. Force-closing orphan
	// tool_calls is part of that same boundary.
	return flipped, nil
}

func (s *Store) ListIncompleteCodexSubagentLaunches(threadID string) (_ []Item, err error) {
	rows, err := s.reader().Query(
		`SELECT `+itemColumns+`
		   FROM items
		   LEFT JOIN payloads ON payloads.thread_id = items.thread_id AND payloads.id = items.payload_id`+servedItemJoin+`
		  WHERE items.thread_id = ?
		    AND items.kind = 'tool_call'
		    AND items.tool_name = 'collab_agent'
		    AND items.is_background = 1
		    AND `+noCompletionSiblingSQL+`
		  ORDER BY items.turn_index, items.item_index`,
		threadID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list incomplete Codex subagent launches for thread %s: %w", threadID, err)
	}
	defer closeRows(rows, "store: list incomplete Codex subagent launches", &err)

	var items []Item
	for rows.Next() {
		it, err := scanItemRow(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan incomplete Codex subagent launch row: %w", err)
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

type CodexSubagentOwnership struct {
	ItemID string
	Meta   string
}

// ListIncompleteCodexSubagentOwnerships returns the compact persisted records
// needed to recover every spawn whose answer has not reached the parent. Those
// are exactly the children that can still emit useful work or whose terminal
// state AO may have missed while offline. Receiver thread ids, canonical agent
// paths, and launch profile metadata all live in meta, so this query never
// joins or loads payload content.
//
// Only live's spawns are recovered: a closed session's children belong to
// another provider thread, which the live session cannot resume them in.
func (s *Store) ListIncompleteCodexSubagentOwnerships(live LiveSession) (_ []CodexSubagentOwnership, err error) {
	threadID := live.threadID
	rows, err := s.reader().Query(
		`SELECT items.id, items.meta
		   FROM items
		  WHERE items.thread_id = ?
		    AND items.turn_index >= `+boundInt+`
		    AND items.kind = 'tool_call'
		    AND items.tool_name = 'collab_agent'
		    AND items.is_background = 1
		    AND json_extract(items.meta, '$.input.tool') IN ('spawn_agent', 'spawnAgent')
		    AND `+noCompletionSiblingSQL+`
		  ORDER BY items.turn_index, items.item_index`,
		threadID, live.firstTurn,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list incomplete Codex subagent ownerships for thread %s: %w", threadID, err)
	}
	defer closeRows(rows, "store: list incomplete Codex subagent ownerships", &err)

	var items []CodexSubagentOwnership
	for rows.Next() {
		var item CodexSubagentOwnership
		if err := rows.Scan(&item.ItemID, &item.Meta); err != nil {
			return nil, fmt.Errorf("store: scan incomplete Codex subagent ownership row: %w", err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// DecorateCodexAgentTasksForTray adds child activity to runtime copies supplied
// by the live provider projection. Spawn history never determines liveness.
func (s *Store) DecorateCodexAgentTasksForTray(threadID string, items []Item) ([]Item, error) {
	return s.decorateLatestDirectSubagentTools(s.reader(), threadID, items)
}

func (s *Store) GetIncompleteCodexSubagentLaunch(threadID, itemID string) (Item, bool, error) {
	row := s.reader().QueryRow(
		`SELECT `+itemColumns+`
		   FROM items
		   LEFT JOIN payloads ON payloads.thread_id = items.thread_id AND payloads.id = items.payload_id`+servedItemJoin+`
		  WHERE items.thread_id = ?
		    AND items.id = ?
		    AND items.kind = 'tool_call'
		    AND items.tool_name = 'collab_agent'
		    AND items.is_background = 1
		    AND `+noCompletionSiblingSQL+``,
		threadID,
		itemID,
	)
	it, err := scanItemRow(row)
	if err == nil {
		return it, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, false, nil
	}
	return Item{}, false, fmt.Errorf("store: get incomplete Codex subagent launch %s on thread %s: %w", itemID, threadID, err)
}

// ListRecoverableClaudeBackgroundLaunches returns Claude backgrounded
// tool_call rows that startup recovery can safely settle. A recoverable
// launch is still running, still live, and has no completion sibling.
//
// It covers both the headless `claude` and interactive `claude-tui`
// providers — they share the Claude background-task lifecycle. claude-tui
// never reconstructs `system/task_started`, so its launches carry
// `is_background=1` with NO `task_id`; we therefore do NOT require one.
// The completion sibling is keyed off the launch id
// (backgroundCompletionID), so the synthetic completion is idempotent
// with or without a task_id. At boot no provider session from the
// previous app instance survives, so every still-running backgrounded
// launch is provably an orphan whose owning session is dead.
//
// This intentionally excludes Codex background projection rows. Codex
// owns those through the ghost-flip/reconcile path, and inactive Codex
// rows can remain status=running with live_background_active=false after
// every child has stopped. Treating those as Claude task orphans makes
// startup scan and log the same unrecoverable rows forever.
//
// Launches with a `pending_background_task_terminals` stash entry are
// included: at boot time no Claude provider session is alive yet, so any
// stash row is by definition orphaned (the observer that would drain it
// is dead). The recovery path drains the stash and uses its data when
// synthesising the completion sibling, so the user sees the real exit
// state rather than a generic session_died/killed badge.
func (s *Store) ListRecoverableClaudeBackgroundLaunches() ([]Item, error) {
	return s.listRecoverableClaudeBackgroundLaunches("")
}

// ListRecoverableClaudeBackgroundLaunchesForThread is the thread-scoped
// variant behind the session-end settle
// (triage.SettleBackgroundLaunchesForSessionEnd): when a Claude session
// closes — user stop, idle reaper, config restart, or process death —
// every still-running backgrounded launch on the thread is provably an
// orphan (background shells die with the CLI process; a later resume
// does not revive them — claude-wire.md §Background task ownership),
// exactly the boot-recovery predicate applied to one thread.
func (s *Store) ListRecoverableClaudeBackgroundLaunchesForThread(threadID string) ([]Item, error) {
	return s.listRecoverableClaudeBackgroundLaunches(threadID)
}

func (s *Store) listRecoverableClaudeBackgroundLaunches(threadID string) (_ []Item, err error) {
	// The unscoped form is the one query in the file with no thread
	// scope, so its plan matters at multi-GB history sizes: the outer
	// predicate is served by the partial idx_items_running_bg_tool_calls
	// (v41 — keep the WHERE terms textually in sync with it), and the
	// `c.completion_of <> ''` term exists solely so the NOT EXISTS probe
	// qualifies for the partial idx_items_completion_of instead of
	// scanning each candidate's thread.
	query := `SELECT ` + itemColumns + `
		   FROM items
		   JOIN threads ON threads.id = items.thread_id
		   LEFT JOIN payloads ON payloads.thread_id = items.thread_id AND payloads.id = items.payload_id` + servedItemJoin + `
		  WHERE ` + turnProviderSQL("items", "threads") + ` IN ('claude', 'claude-tui', 'agy')
		    AND items.kind = 'tool_call'
		    AND items.status = 'running'
		    AND items.is_background = 1
		    AND COALESCE(json_extract(items.meta, '$.live_background_active'), 1) != 0
		    AND ` + noCompletionSiblingSQL
	var args []any
	if threadID != "" {
		query += ` AND items.thread_id = ?`
		args = append(args, threadID)
	}
	rows, err := s.reader().Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list recoverable Claude background launches: %w", err)
	}
	defer closeRows(rows, "store: list recoverable Claude background launches", &err)

	var items []Item
	for rows.Next() {
		it, err := scanItemRow(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan recoverable Claude bg launch row: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ThreadID != items[j].ThreadID {
			return items[i].ThreadID < items[j].ThreadID
		}
		if items[i].TurnIndex != items[j].TurnIndex {
			return items[i].TurnIndex < items[j].TurnIndex
		}
		return items[i].ItemIndex < items[j].ItemIndex
	})
	return items, nil
}

// EndedClaudeTask reports whether the store records the end of every
// tool call bound to a Claude task, and names those calls. A call is
// running while its status is `running`, unless it is a background launch
// the schema marked inactive or a completion sibling settled (a parked
// stop settles nothing). A task no call names is not known to have ended:
// its row may not have landed yet. Served by idx_items_meta_task_id.
func (s *Store) EndedClaudeTask(threadID, taskID string) (_ bool, _ []string, err error) {
	if strings.TrimSpace(taskID) == "" {
		return false, nil, nil
	}
	rows, err := s.reader().Query(
		`SELECT items.id,
		        items.status = 'running'
		        AND (items.is_background = 0
		             OR (COALESCE(json_extract(items.meta, '$.live_background_active'), 1) != 0
		                 AND `+noCompletionSiblingSQL+`))
		   FROM items
		  WHERE items.thread_id = ?
		    AND json_extract(items.meta, '$.task_id') = ?
		    AND items.kind = 'tool_call'`,
		threadID, taskID,
	)
	if err != nil {
		return false, nil, fmt.Errorf("store: ended claude task %s/%s: %w", threadID, taskID, err)
	}
	defer closeRows(rows, "store: ended claude task", &err)
	var ids []string
	for rows.Next() {
		var id string
		var running bool
		if err := rows.Scan(&id, &running); err != nil {
			return false, nil, fmt.Errorf("store: scan ended claude task %s/%s: %w", threadID, taskID, err)
		}
		if running {
			return false, nil, nil
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return false, nil, fmt.Errorf("store: iterate ended claude task %s/%s: %w", threadID, taskID, err)
	}
	return len(ids) > 0, ids, nil
}

// LiveAgentRunRows names the rows through which the Claude agent whose
// transcript root is rootID still runs: the root, and every resume
// carrier stamped with it, that is a running tool call. A background one
// runs while no ending sibling settled it and the schema did not mark it
// inactive; a parked stop settles nothing. No rows means the agent's last
// run has ended.
func (s *Store) LiveAgentRunRows(threadID, rootID string) (_ []string, err error) {
	if strings.TrimSpace(rootID) == "" {
		return nil, nil
	}
	const running = `items.kind = 'tool_call'
		       AND items.status = 'running'
		       AND (items.is_background = 0
		            OR (COALESCE(json_extract(items.meta, '$.live_background_active'), 1) != 0
		                AND ` + noCompletionSiblingSQL + `))`
	rows, err := s.reader().Query(
		`SELECT items.id FROM items
		  WHERE items.thread_id = ?1 AND items.id = ?2
		    AND `+running+`
		 UNION ALL
		 SELECT items.id FROM items INDEXED BY idx_items_transcript_root
		  WHERE items.thread_id = ?1
		    AND json_extract(items.meta, '$.transcript_root_id') = ?2
		    AND `+running,
		threadID, rootID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: live runs of agent %s/%s: %w", threadID, rootID, err)
	}
	defer closeRows(rows, "store: live runs", &err)
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: scan live run of agent %s/%s: %w", threadID, rootID, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate live runs of agent %s/%s: %w", threadID, rootID, err)
	}
	return ids, nil
}
