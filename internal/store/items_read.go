package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"agent-overflow/internal/agentmeta"
)

// FindStreamItemByProviderItemID resolves a turn's assistant text or
// thinking row from the provider's item id stored in items.meta. A settled
// block with no stream in memory finds its row this way: every block of a
// background agent, which never streams, a transcript snapshot and a
// repeated stop. A root prose block of a posts turn can stand in several
// rows: StreamItemsByProviderItemID reads them all.
func (s *Store) FindStreamItemByProviderItemID(threadID string, turnIndex int, kind, parentID, providerItemID string) (Item, bool, error) {
	items, err := s.streamItemsByProviderItemID(threadID, turnIndex, kind, parentID, providerItemID, 1)
	if err != nil || len(items) == 0 {
		return Item{}, false, err
	}
	return items[0], true, nil
}

// maxBlockSegments bounds the rows one read of a block's segments returns.
// A segment needs a control line, so no block comes near it.
const maxBlockSegments = 100_000

// StreamItemsByProviderItemID is every row of one provider prose block, in
// timeline order: the segments a posts turn split it into.
func (s *Store) StreamItemsByProviderItemID(threadID string, turnIndex int, kind, parentID, providerItemID string) ([]Item, error) {
	return s.streamItemsByProviderItemID(threadID, turnIndex, kind, parentID, providerItemID, maxBlockSegments)
}

// streamItemsByProviderItemID reads the first limit rows of one provider
// block. idx_items_provider_item keeps the lookup off the turn's other
// rows.
func (s *Store) streamItemsByProviderItemID(threadID string, turnIndex int, kind, parentID, providerItemID string, limit int) ([]Item, error) {
	// idx_items_provider_item finds the id on the local and lineage arms;
	// the turn keeps the imported arms on the chunks that hold it.
	selection, err := materializedIDSelection(s.reader(), threadID, timelineSelection{
		Columns: timelineIDColumns,
		Turn:    boundInt, TurnArgs: []any{turnIndex},
		Where: `items.kind = ` + boundText + `
		    AND items.parent_id = ` + boundText + `
		    AND json_extract(items.meta, '$.provider_item_id') = ?`,
		WhereArgs: []any{kind, parentID, providerItemID},
	}, "item_index ASC", limit)
	if err != nil {
		return nil, err
	}
	items, err := queryHydratedTimelineItems(s.reader(), threadID, selection)
	if err != nil {
		return nil, fmt.Errorf("store: find stream items by provider item id: %w", err)
	}
	return items, nil
}

// TurnItemIDsWithPrefix returns the ids of turnIndex's logical rows that
// start with prefix, in no order: the sequenced user rows of a turn
// (`user:<turn>:<scope>:`) without reading the turn's other rows.
func (s *Store) TurnItemIDsWithPrefix(threadID string, turnIndex int, prefix string) ([]string, error) {
	if prefix == "" || prefix[len(prefix)-1] == 0xff {
		return nil, fmt.Errorf("store: turn item id prefix %q has no upper bound", prefix)
	}
	query, args, err := timelineArms(s.reader(), threadID, timelineSelection{
		Columns:   func(string, string) string { return "items.id AS id" },
		Turn:      boundInt,
		TurnArgs:  []any{turnIndex},
		Where:     `items.id >= ? AND items.id < ?`,
		WhereArgs: []any{prefix, prefix[:len(prefix)-1] + string([]byte{prefix[len(prefix)-1] + 1})},
	})
	if err != nil {
		return nil, err
	}
	ids, err := queryIDs(s.reader(), query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: turn item ids with prefix %q for %s/%d: %w", prefix, threadID, turnIndex, err)
	}
	return ids, nil
}

// ListUnsettledTurnItems returns turnIndex's running and streaming rows in
// timeline order, read through idx_items_unsettled rather than the turn.
// FilterCut keeps a fork's lineage arms on that index: ranging over the cut
// would walk the ancestor's history below it.
func (s *Store) ListUnsettledTurnItems(threadID string, turnIndex int) ([]Item, error) {
	selection, err := timelineIDSelection(s.reader(), threadID, timelineSelection{
		Turn: boundInt, TurnArgs: []any{turnIndex},
		FilterCut: true,
		Where:     `items.status IN ('running', 'streaming')`,
	})
	if err != nil {
		return nil, err
	}
	items, err := queryHydratedTimelineItems(s.reader(), threadID, selection)
	if err != nil {
		return nil, fmt.Errorf("store: list unsettled items for thread %s turn %d: %w", threadID, turnIndex, err)
	}
	return items, nil
}

// LastTurnOutputItem returns turnIndex's last output row (outputRowSQL):
// the answer the turn gave, which in a posts turn is its last post. The
// main-timeline predicate puts every arm on the covering top-level indexes
// (v136), so the read passes over no subagent child row.
func (s *Store) LastTurnOutputItem(threadID string, turnIndex int) (Item, bool, error) {
	return s.lastOutputItem(threadID, &turnIndex)
}

// LastOutputItem is LastTurnOutputItem over the whole thread: its newest
// output row, in whichever turn that is. The arms walk the top-level
// indexes newest first and stop at the first output row.
func (s *Store) LastOutputItem(threadID string) (Item, bool, error) {
	return s.lastOutputItem(threadID, nil)
}

// lastOutputItem returns the newest output row, in turnIndex when it is
// non-nil.
func (s *Store) lastOutputItem(threadID string, turnIndex *int) (Item, bool, error) {
	sel := timelineSelection{
		Where:   mainTimelineFilterFor("items.") + ` AND ` + outputRowSQL(armPostsByRowID),
		OrderBy: "turn_index DESC, item_index DESC",
		Limit:   1,
	}
	scope := "thread " + threadID
	if turnIndex != nil {
		sel.Turn, sel.TurnArgs = boundInt, []any{*turnIndex}
		scope += " turn " + strconv.Itoa(*turnIndex)
	}
	selection, err := timelineIDSelection(s.reader(), threadID, sel)
	if err != nil {
		return Item{}, false, err
	}
	item, found, err := queryOneHydratedTimelineItem(s.reader(), threadID, selection)
	if err != nil {
		return Item{}, false, fmt.Errorf("store: last output of %s: %w", scope, err)
	}
	return item, found, nil
}

// ListTurnItemsOfKind returns turnIndex's rows of kind in timeline order,
// hydrating only those rows.
func (s *Store) ListTurnItemsOfKind(threadID string, turnIndex int, kind string) ([]Item, error) {
	selection, err := timelineIDSelection(s.reader(), threadID, timelineSelection{
		Turn: boundInt, TurnArgs: []any{turnIndex},
		Where:     `items.kind = ` + boundText,
		WhereArgs: []any{kind},
	})
	if err != nil {
		return nil, err
	}
	items, err := queryHydratedTimelineItems(s.reader(), threadID, selection)
	if err != nil {
		return nil, fmt.Errorf("store: list %s items for thread %s turn %d: %w", kind, threadID, turnIndex, err)
	}
	return items, nil
}

// ListTurnSummaryOnlyDiffItems returns the thread's own rows of turnIndex
// whose tool_result payload carries a summary-only inline diff, in timeline
// order: the rows a Codex turn diff can upgrade. A turn diff belongs to the
// live turn, which holds no inherited or imported rows. The rows are found
// through idx_payloads_summary_only_diff, so a read costs every
// summary-only payload of the thread rather than the turn's rows. That
// includes the payloads of earlier turns no diff upgraded: two changes to
// one path in a turn, a change the diff has no section for, a row that is
// not a file change, a turn that sent no diff.
func (s *Store) ListTurnSummaryOnlyDiffItems(threadID string, turnIndex int) ([]Item, error) {
	items, err := queryHydratedTimelineItems(s.reader(), threadID, fixedIDSelection(`
		SELECT items.id
		  FROM payloads INDEXED BY idx_payloads_summary_only_diff
		  CROSS JOIN items
		    ON items.thread_id = payloads.thread_id AND items.payload_id = payloads.id
		 WHERE payloads.thread_id = ?
		   AND `+summaryOnlyDiffPayloadSQL+`
		   AND items.turn_index = `+boundInt,
		threadID, turnIndex,
	))
	if err != nil {
		return nil, fmt.Errorf("store: list summary-only diff items for thread %s turn %d: %w", threadID, turnIndex, err)
	}
	return items, nil
}

// ListTopLevelAgyPromptItems returns the top-level user_text and
// AskUserQuestion rows of live's session in timeline order without
// hydrating assistant text, thinking, tool outputs, or subagent child rows.
// Used by Antigravity fork and rollback slicing so long threads do not
// hydrate tens of thousands of non-prompt rows. The rows are the live
// session's, from its first turn: a closed session's prompts are in no
// native conversation the live one holds.
func (s *Store) ListTopLevelAgyPromptItems(live LiveSession) ([]Item, error) {
	threadID := live.threadID
	selection, err := timelineIDSelection(s.reader(), threadID, timelineSelection{
		Turn: boundInt, TurnArgs: []any{live.firstTurn}, FromTurn: true,
		Where: mainTimelineFilterFor("items.") + ` AND (
			(items.kind = 'user_text' AND items.role = 'user')
			OR (items.kind = 'tool_call' AND items.tool_name = 'AskUserQuestion')
		)`,
		OrderBy: "turn_index ASC, item_index ASC",
	})
	if err != nil {
		return nil, err
	}
	items, err := queryHydratedTimelineItems(s.reader(), threadID, selection)
	if err != nil {
		return nil, fmt.Errorf("store: list top-level agy prompt items for thread %s: %w", threadID, err)
	}
	return items, nil
}

// HasTopLevelAgyPromptBefore reports whether live's session contains at
// least one completed top-level visible user_text row or prompt-dispatched
// AskUserQuestion strictly before (beforeTurn, beforeItem) in timeline order.
// Uses Limit 1 on the top-level timeline indexes so anchored Antigravity
// rollbacks and forks avoid scanning thread history.
func (s *Store) HasTopLevelAgyPromptBefore(live LiveSession, beforeTurn, beforeItem int) (bool, error) {
	threadID := live.threadID
	selection, err := timelineIDSelection(s.reader(), threadID, timelineSelection{
		Turn: boundInt, TurnArgs: []any{live.firstTurn}, FromTurn: true,
		Where: mainTimelineFilterFor("items.") + ` AND (
			(items.kind = 'user_text' AND items.role = 'user'
				AND (items.status = '' OR items.status = 'completed')
				AND NOT (json_valid(items.meta) AND COALESCE(json_extract(items.meta, '$.wire_only'), 0) = 1))
			OR (items.kind = 'tool_call' AND items.tool_name = 'AskUserQuestion'
				AND json_valid(items.meta) AND COALESCE(json_extract(items.meta, '$.prompt_dispatched'), 0) = 1)
		) AND (items.turn_index < ` + boundInt + ` OR (items.turn_index = ` + boundInt + ` AND items.item_index < ` + boundInt + `))`,
		WhereArgs: []any{beforeTurn, beforeTurn, beforeItem},
		OrderBy:   "turn_index ASC, item_index ASC",
		Limit:     1,
	})
	if err != nil {
		return false, err
	}
	_, found, err := queryOneHydratedTimelineItem(s.reader(), threadID, selection)
	if err != nil {
		return false, fmt.Errorf("store: check prior agy prompt for thread %s: %w", threadID, err)
	}
	return found, nil
}

// ListItems returns every logical row of the thread, the rows Claude
// discarded marked (Item.DiscardedBy). It reads the whole history, so it
// takes a history read slot.
func (s *Store) ListItems(threadID string) ([]Item, error) {
	return historyReadSnapshot(context.Background(), s, "list items", func(q sqlQueryer) ([]Item, error) {
		items, err := queryHydratedTimelineItems(q, threadID, fixedIDSelection(`SELECT id FROM timeline_items WHERE thread_id = ?`, threadID))
		if err != nil {
			return nil, fmt.Errorf("store: list items for thread %s: %w", threadID, err)
		}
		return s.decorateDiscardedRows(q, threadID, items)
	})
}

// UserTextMeta is the turn and stored meta of one user_text row.
type UserTextMeta struct {
	TurnIndex int
	Meta      string
}

// ListUserTextMetaBefore returns the turn and meta of every logical
// user_text row with role user of live's session in turns below
// beforeTurnIndex, nested rows included, in no particular order. It reads
// two columns of those rows instead of hydrating the whole thread.
func (s *Store) ListUserTextMetaBefore(ctx context.Context, live LiveSession, beforeTurnIndex int) ([]UserTextMeta, error) {
	threadID := live.threadID
	if beforeTurnIndex <= 0 {
		return nil, nil
	}
	return historyReadSnapshot(ctx, s, "list user text meta", func(q sqlQueryer) ([]UserTextMeta, error) {
		query, args, err := timelineArms(q, threadID, timelineSelection{
			Turn: boundInt, TurnArgs: []any{live.firstTurn}, FromTurn: true,
			Columns:   func(string, string) string { return `items.turn_index AS turn_index, items.meta AS meta` },
			Where:     `items.kind = 'user_text' AND items.role = 'user' AND items.turn_index < ` + boundInt,
			WhereArgs: []any{beforeTurnIndex},
		})
		if err != nil {
			return nil, err
		}
		rows, err := q.Query(query, args...)
		if err != nil {
			return nil, fmt.Errorf("store: list user text meta for %s: %w", threadID, err)
		}
		var out []UserTextMeta
		for rows.Next() {
			var row UserTextMeta
			if err := rows.Scan(&row.TurnIndex, &row.Meta); err != nil {
				return nil, errors.Join(fmt.Errorf("store: scan user text meta for %s: %w", threadID, err), rows.Close())
			}
			out = append(out, row)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("store: list user text meta for %s: %w", threadID, err)
		}
		return out, nil
	})
}

// TurnHasItems reports whether turnIndex holds any row.
func (s *Store) TurnHasItems(threadID string, turnIndex int) (bool, error) {
	var found bool
	if err := s.reader().QueryRow(
		`SELECT EXISTS (SELECT 1 FROM timeline_items WHERE thread_id = ? AND turn_index = `+boundInt+`)`,
		threadID, turnIndex,
	).Scan(&found); err != nil {
		return false, fmt.Errorf("store: read whether turn %s/%d has rows: %w", threadID, turnIndex, err)
	}
	return found, nil
}

// TurnInPosts reports whether turnIndex of threadID is a posts turn by
// its rows: a top-level row of it, the thread's own or one a pointer fork
// shows, stands in posts (PostsTurn or PostsPost). It is the mode of a
// turn whose process is gone, for a row written into it then. Imported
// history reads PostsNone, so an imported turn is never one.
func (s *Store) TurnInPosts(threadID string, turnIndex int) (bool, error) {
	selection, err := timelineIDSelection(s.reader(), threadID, timelineSelection{
		Where:    mainTimelineFilterFor("items.") + ` AND ` + armPostsByRowID + ` <> ` + strconv.Itoa(PostsNone),
		Turn:     boundInt,
		TurnArgs: []any{turnIndex},
		OrderBy:  "turn_index DESC, item_index DESC",
		Limit:    1,
	})
	if err != nil {
		return false, err
	}
	var found bool
	if err := s.reader().QueryRow(`SELECT EXISTS (`+selection.sql+`)`, selection.args...).Scan(&found); err != nil {
		return false, fmt.Errorf("store: read whether turn %s/%d is a posts turn: %w", threadID, turnIndex, err)
	}
	return found, nil
}

// ListTurnItems returns turnIndex's logical rows in timeline order.
func (s *Store) ListTurnItems(threadID string, turnIndex int) ([]Item, error) {
	selection, err := turnIDSelection(s.reader(), threadID, turnIndex)
	if err != nil {
		return nil, err
	}
	items, err := queryHydratedTimelineItems(s.reader(), threadID, selection)
	if err != nil {
		return nil, fmt.Errorf("store: list turn items for thread %s turn %d: %w", threadID, turnIndex, err)
	}
	return items, nil
}

func (s *Store) LastTurnIndex(threadID string) (int, error) {
	index, err := s.lastTurnIndex(threadID)
	return int(index.Int64), err
}

// NextTurnIndex reserves known turns even when they have no cached items yet.
// An empty thread starts at zero; unlike LastTurnIndex, zero is not ambiguous.
// The next turn is never before the live session's first turn: a closed
// session's boundary turn is never a provider turn, and a switch can close
// a session before its boundary turn holds a row.
func (s *Store) NextTurnIndex(threadID string) (int, error) {
	next, _, err := s.NextTurn(threadID)
	return next, err
}

// NextTurn is NextTurnIndex with the start of the live session, which the
// same read finds: the zero SessionStart for a thread that never switched.
func (s *Store) NextTurn(threadID string) (next int, start SessionStart, err error) {
	index, err := s.lastTurnIndex(threadID)
	if err != nil {
		return 0, SessionStart{}, err
	}
	start, err = liveSessionStartQ(s.reader(), threadID)
	if err != nil || !index.Valid {
		return start.FirstTurn, start, err
	}
	return max(int(index.Int64)+1, start.FirstTurn), start, nil
}

// LiveTurnIndex is the turn a provider event files into when no turn is
// open: the last turn, or the live session's first turn while the live
// session holds none, so nothing files into a closed session's boundary
// turn. A thread that never switched reads LastTurnIndex.
func (s *Store) LiveTurnIndex(threadID string) (int, error) {
	last, err := s.LastTurnIndex(threadID)
	if err != nil {
		return 0, err
	}
	start, err := liveSessionStartQ(s.reader(), threadID)
	if err != nil {
		return 0, err
	}
	return max(last, start.FirstTurn), nil
}

// LiveSessionStart is the start of threadID's live session: one statement.
func (s *Store) LiveSessionStart(threadID string) (SessionStart, error) {
	return liveSessionStartQ(s.reader(), threadID)
}

// lastTurnIndex reads the newest row through the timeline arms, each an
// index walk that stops at its first row, and the thread's own turn rows.
// A fork owns the row of its cut turn and every later one, so no turn row
// it inherits is newer than its own.
func (s *Store) lastTurnIndex(threadID string) (sql.NullInt64, error) {
	return lastTurnIndexQ(s.reader(), threadID)
}

func lastTurnIndexQ(q sqlQueryer, threadID string) (sql.NullInt64, error) {
	newest, args, err := timelineArms(q, threadID, timelineSelection{
		Columns: timelineIDColumns,
		OrderBy: "turn_index DESC, item_index DESC",
		Limit:   1,
	})
	if err != nil {
		return sql.NullInt64{}, err
	}
	var maxIndex sql.NullInt64
	if err := q.QueryRow(
		`SELECT MAX(turn_index)
		   FROM (
		         SELECT turn_index FROM (`+newest+`)
		         UNION ALL
		         SELECT MAX(turn_index) FROM turns WHERE thread_id = ?
		        )`,
		append(args, threadID)...,
	).Scan(&maxIndex); err != nil {
		return sql.NullInt64{}, fmt.Errorf("store: last turn index: %w", err)
	}
	return maxIndex, nil
}

func (s *Store) FindTurnItem(threadID string, turnIndex int, kind string) (Item, bool, error) {
	selection, err := timelineIDSelection(s.reader(), threadID, timelineSelection{
		Turn: boundInt, TurnArgs: []any{turnIndex},
		Where: "items.kind = " + boundText, WhereArgs: []any{kind},
		OrderBy: "item_index DESC", Limit: 1,
	})
	if err != nil {
		return Item{}, false, err
	}
	item, found, err := queryOneHydratedTimelineItem(s.reader(), threadID, selection)
	if err != nil {
		return Item{}, false, fmt.Errorf("store: find turn item: %w", err)
	}
	return item, found, nil
}

// FindToolCallItemByTaskID resolves a thread's tool_call row whose persisted
// items.meta JSON carries a top-level task_id matching taskID. Used by the
// background completion router when a Claude task_updated/task_notification
// event arrives without an inline tool_use_id — most commonly after a
// reconnect with a fresh parser, when the adapter's in-memory
// task_id ↔ tool_use_id map has been dropped.
//
// The query is O(log N) thanks to the partial expression indexes
// idx_items_meta_task_id and idx_import_history_items_task_lookup, which
// materialise json_extract(meta, '$.task_id') for the narrow subset of
// rows that actually carry a task_id. The task's completion siblings, its
// bells and an agent's wake rows carry the task_id too, and are newer than
// the tool call, so the kind is filtered over the handful of rows one
// task_id matches.
//
// Empty taskID returns (Item{}, false, nil) so callers can short-circuit
// without a DB round-trip.
func (s *Store) FindToolCallItemByTaskID(threadID, taskID string) (Item, bool, error) {
	if taskID == "" {
		return Item{}, false, nil
	}
	selection, err := timelineKeyedIDSelection(s.reader(), threadID,
		"items.updated_at AS updated_at",
		"json_extract(items.meta, '$.task_id') = ? AND items.kind = 'tool_call'", []any{taskID},
		"updated_at DESC", 1)
	if err != nil {
		return Item{}, false, err
	}
	item, found, err := queryOneHydratedTimelineItem(s.reader(), threadID, selection)
	if err != nil {
		return Item{}, false, fmt.Errorf("store: find tool call by task id %s: %w", taskID, err)
	}
	return item, found, nil
}

// FindOriginalAgentLaunchByTaskID resolves the ORIGINAL launch row a
// Claude task belongs to: the OLDEST tool_call on threadID carrying
// taskID in its persisted meta, excluding excludeItemID (the caller's
// own row). It exists for the resume-carrier identity copy
// (triage's keep-running flip): a §E6 resume rebinds the task onto the
// resuming tool's OWN row and stamps the same task_id there, so
// FindToolCallItemByTaskID's newest-first pick would hand the carrier
// back to itself. Oldest-first with the carrier excluded is the first
// binding — the original Agent/Task launch — even across repeated
// resumes, whose carriers are all younger than the launch.
//
// Same index as FindToolCallItemByTaskID (idx_items_meta_task_id);
// the exclusion and ordering are post-index refinements over the
// handful of rows one task_id can match.
func (s *Store) FindOriginalAgentLaunchByTaskID(threadID, taskID, excludeItemID string) (Item, bool, error) {
	if taskID == "" {
		return Item{}, false, nil
	}
	selection, err := timelineKeyedIDSelection(s.reader(), threadID,
		"items.created_at AS created_at",
		"json_extract(items.meta, '$.task_id') = ? AND items.id <> ?", []any{taskID, excludeItemID},
		"created_at ASC", 1)
	if err != nil {
		return Item{}, false, err
	}
	item, found, err := queryOneHydratedTimelineItem(s.reader(), threadID, selection)
	if err != nil {
		return Item{}, false, fmt.Errorf("store: find original agent launch by task id %s: %w", taskID, err)
	}
	return item, found, nil
}

// FindUserTextItemBySendID returns the thread's reader-authored `user_text`
// row carrying the client-minted send id, anywhere in retained history.
//
// The ONE caller is the send-idempotency check: a client re-sends the same
// frame after a socket died under it, and the backend has to tell "this
// arrived twice" from "this is a new message". It runs on EVERY send, so the
// match is made through sparse send-id indexes on both physical timeline arms;
// at most one row is hydrated. Newer messages cannot age out an accepted send.
//
// Every AO send is a reader-authored row, and
// the wire-only injections and subagent child prompts it excludes carry no
// send id to match.
//
// Keep json_valid alongside the lookup and its partial indexes: malformed
// neighbouring metadata must never fail every send. Existing task-id indexes
// currently reject such writes (TestBothTimelineArmsRefuseMetaTheLookupCouldNotRead).
//
// An empty send id is not found, without a query:
// every app-internal injector leaves the id unset, and matching those against
// each other would collapse unrelated messages into one.
func (s *Store) FindUserTextItemBySendID(threadID, sendID string) (Item, bool, error) {
	if sendID == "" {
		return Item{}, false, nil
	}
	selection, err := sendIdentityQuery(s.reader(), threadID, sendID)
	if err != nil {
		return Item{}, false, err
	}
	item, found, err := queryOneHydratedTimelineItem(s.reader(), threadID, selection)
	if err != nil {
		return Item{}, false, fmt.Errorf("store: find user text item by send id for thread %s: %w", threadID, err)
	}
	if found {
		return item, true, nil
	}
	selection, err = joinedSendIdentityQuery(s.reader(), threadID, sendID)
	if err != nil {
		return Item{}, false, err
	}
	item, found, err = queryOneHydratedTimelineItem(s.reader(), threadID, selection)
	if err != nil {
		return Item{}, false, fmt.Errorf("store: find joined user text item by send id for thread %s: %w", threadID, err)
	}
	return item, found, nil
}

func sendIdentityQuery(q sqlQueryer, threadID, sendID string) (idSelection, error) {
	return timelineIDSelection(q, threadID, timelineSelection{
		KeyFirst: true,
		Where: readerAuthoredUserTextFilterFor("items.") +
			` AND json_valid(items.meta) AND json_extract(items.meta, '$.sendId') IS NOT NULL
			  AND json_extract(items.meta, '$.sendId') = ?`,
		WhereArgs: []any{sendID},
		Limit:     1,
	})
}

// joinedSendIdentityQuery is the second arm of the send-identity lookup:
// the row a MERGED outbound message left behind answers for every send id
// it folded in, and only its first member sits on `$.sendId`
// (usermessage.Meta.JoinedSendIDs). A multi-valued key cannot live in an
// expression index, so the sparse
// idx_*_joined_send_ids indexes narrow the candidate set to the joined rows
// of this thread — normally none, single digits at worst — and `json_each`
// compares the array inside SQL rather than carrying metas back into Go.
//
// `json_extract(... '$.joinedSendIds') IS NOT NULL` is repeated verbatim from
// the index predicate: SQLite applies a partial index only when the query
// textually implies its WHERE clause.
func joinedSendIdentityQuery(q sqlQueryer, threadID, sendID string) (idSelection, error) {
	return timelineIDSelection(q, threadID, timelineSelection{
		Where: readerAuthoredUserTextFilterFor("items.") +
			` AND json_valid(items.meta)
			  AND json_extract(items.meta, '$.joinedSendIds') IS NOT NULL
			  AND EXISTS (SELECT 1 FROM json_each(items.meta, '$.joinedSendIds') WHERE json_each.value = ?)`,
		WhereArgs: []any{sendID},
		Limit:     1,
	})
}

// FindProvisionalSubagentPrompt returns the oldest launch-scoped prompt
// row under parentID that still carries the provisional marker and whose
// summary is exactly `content`.
//
// It is the reconciliation half of the §E6 resume prompt: that row is
// minted from the rebind `system/task_started` (which has no provider
// uuid to give) and the session mirror later delivers the agent's copy of
// the same text WITH a uuid. Without this lookup the transcript row lands as
// a second `user:wire:<uuid>` duplicate below the answer it asked for.
//
// The non-empty `parent_id` term is load-bearing: it is the predicate of the partial
// idx_items_parent (thread_id, parent_id) index, and SQLite cannot prove
// it from a bound parameter. The meta LIKE is a cheap post-index filter
// over the handful of rows one launch scope holds; the exact comparison
// is the summary equality, in SQL rather than in Go so a long agent
// prompt is never carried back across the boundary to be discarded.
func (s *Store) FindProvisionalSubagentPrompt(threadID, parentID, content string) (Item, bool, error) {
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(parentID) == "" {
		return Item{}, false, nil
	}
	item, found, err := queryOneHydratedTimelineItem(
		s.reader(), threadID, fixedIDSelection(
			`SELECT id FROM items
		  WHERE thread_id = ?
		    AND parent_id = `+boundText+`
		    AND parent_id <> ''
		    AND kind = 'user_text'
		    AND summary = ?
		    AND meta LIKE '%subagent_prompt_provisional%'
		    AND COALESCE(json_extract(meta, '$.provider_item_id'), '') = ''
		  ORDER BY turn_index, item_index
		  LIMIT 1`,
			threadID, parentID, content,
		))
	if err != nil {
		return Item{}, false, fmt.Errorf("store: find provisional subagent prompt %s/%s: %w", threadID, parentID, err)
	}
	return item, found, nil
}

// GetThreadItemByPayloadID returns the newest item on threadID whose
// payload_id OR input_payload_id matches payloadID, so a payload id is
// not usable outside the thread that references it. The rows are found
// through the payload keys (ownPayloadRowArms), never by scanning the
// thread: a single OR-clause over the two local columns would send SQLite
// onto the broad thread_id index, on every lazy-load click. A pointer
// fork's inherited rows are found the same way (inheritedPayloadRowArms).
func (s *Store) GetThreadItemByPayloadID(threadID, payloadID string) (Item, bool, error) {
	q := s.reader()
	depth, err := forkLineageDepth(q, threadID)
	if err != nil {
		return Item{}, false, err
	}
	const columns = "items.id AS id, items.updated_at AS updated_at"
	rows, arms := ownPayloadRowArms(columns), payloadRowArmCount
	if depth > 0 {
		rows += "\n		UNION ALL\n		" + inheritedPayloadRowArms(columns, allLevels, "?", "?")
		arms += payloadRowArmCount
	}
	item, found, err := queryOneHydratedTimelineItem(
		q, threadID, fixedIDSelection(
			`SELECT id FROM (
		     `+rows+`
		 )
		 ORDER BY updated_at DESC
		 LIMIT 1`,
			repeatArgs(arms, []any{threadID, payloadID})...,
		))
	if err != nil {
		return Item{}, false, fmt.Errorf("store: get item by payload id %s on thread %s: %w", payloadID, threadID, err)
	}
	return item, found, nil
}

// readerAuthoredUserTextFilterFor matches the user_text rows the reader
// actually typed: top-level (subagent child prompts excluded) and not
// wire-only (context injections the send path marks in meta). It is the
// SQL counterpart of the frontend's `isReaderAuthoredUserText`; the
// json_valid guard keeps one corrupt meta blob from failing the whole
// read (the lifecycle queries guard the same way).
//
// The empty-`parent_id` plus `kind = 'user_text'` prefix is also what makes
// the partial index idx_items_user_text (migration v73) apply: SQLite
// uses a partial index only when the query's predicates TEXTUALLY imply
// the index's WHERE clause, so neither term may be dropped or reordered
// into a form that no longer states both.
func readerAuthoredUserTextFilterFor(alias string) string {
	return topLevelItemsFilterFor(alias) + " AND " + userMessageTickFilterFor(alias)
}

func userMessageTickFilterFor(alias string) string {
	return alias + `kind = 'user_text'
	  AND COALESCE(CASE WHEN json_valid(` + alias + `meta) THEN json_extract(` + alias + `meta, '$.wire_only') END, 0) != 1`
}

var readerAuthoredUserTextFilter = readerAuthoredUserTextFilterFor("")

// AgentMessageFilterFor matches the user_text rows an agent wrote, not the
// person: `meta.origin` names an agent thread or the wake supervisor, and
// the row does not carry the composer's `expandComposerCommands`, which a
// headless Claude join of the person's message after an agent's keeps. It is
// the SQL twin of agentmeta.IsAgentMessage (pinned by
// TestAgentMessageClassifierAgreesInGoAndSQL).
//
// The person's messages are the reader-authored rows without it: the nav
// rail's ticks and the composer's recall. The send-identity reads keep
// agent rows, which carry the send ids a retry or a wake is found by.
func AgentMessageFilterFor(alias string) string {
	return `(COALESCE(CASE WHEN json_valid(` + alias + `meta) THEN json_extract(` + alias + `meta, '$.origin') END, '') IN ('` + agentmeta.OriginAgentThread + `', '` + agentmeta.OriginAgentWake + `')
	  AND COALESCE(CASE WHEN json_valid(` + alias + `meta) THEN json_extract(` + alias + `meta, '$.expandComposerCommands') END, 0) != 1)`
}

// personMessageFilterFor is readerAuthoredUserTextFilterFor less the agents'
// messages. Its prefix is the reader filter's, so idx_items_user_text still
// applies.
func personMessageFilterFor(alias string) string {
	return readerAuthoredUserTextFilterFor(alias) + " AND NOT " + AgentMessageFilterFor(alias)
}

// UserMessageTick is one nav-rail tick: a reader-authored user message's
// id plus its position, small enough that a whole thread's list ships in
// one read. The position pair is what lets the frontend splice the
// loaded window's live-derived ticks over the store's baseline.
type UserMessageTick struct {
	ID        string `json:"id"`
	TurnIndex int    `json:"turnIndex"`
	ItemIndex int    `json:"itemIndex"`
}

// navRailTickFilter returns the WHERE clause and arguments selecting
// reader-authored user message ticks for a resolved timeline scope.
// Shared by ListCompactNavTicks and ListThreadUserMessageTicks so both
// nav-rail paths cannot drift.
func navRailTickFilter(scope timelineScope) (string, []any) {
	if scope.selection.ScopeRootID == "" {
		return personMessageFilterFor("items."), nil
	}
	filter, filterArgs := scope.filter("items.")
	filter += " AND " + userMessageTickFilterFor("items.") + " AND NOT " + AgentMessageFilterFor("items.")
	return filter, filterArgs
}

// CompactNavTicks encodes every reader-authored user message position in a
// transcript without per-tick UUIDs. Runs is flat triples
// [startTurn, itemIndex, count, ...] where count consecutive turns starting at
// startTurn each carry a tick at itemIndex. FirstItemID / LastItemID let the
// nav rail's jump-to-first and jump-to-latest buttons resolve without an extra
// round trip.
type CompactNavTicks struct {
	Runs        []int  `json:"runs"`
	FirstItemID string `json:"firstItemId,omitempty"`
	LastItemID  string `json:"lastItemId,omitempty"`
}

// ListCompactNavTicks returns run-length-encoded user message coordinates plus
// edge item ids from one read snapshot.
func (s *Store) ListCompactNavTicks(ctx context.Context, threadID string, selection TimelineSelection) (CompactNavTicks, error) {
	return historyReadSnapshot(ctx, s, "compact nav ticks", func(q sqlQueryer) (_ CompactNavTicks, err error) {
		scope, err := s.resolveTimelineScope(q, threadID, selection)
		if err != nil {
			return CompactNavTicks{}, err
		}
		filter, filterArgs := navRailTickFilter(scope)
		sqlStr, args, err := timelineArms(q, threadID, timelineSelection{
			Columns: func(string, string) string {
				return `items.id AS id, items.turn_index AS turn_index, items.item_index AS item_index`
			},
			Where: filter, WhereArgs: filterArgs,
			OrderBy: "turn_index ASC, item_index ASC",
		})
		if err != nil {
			return CompactNavTicks{}, err
		}
		rows, err := q.Query(sqlStr, args...)
		if err != nil {
			return CompactNavTicks{}, fmt.Errorf("store: list compact nav ticks on thread %s: %w", threadID, err)
		}
		defer closeRows(rows, "store: list compact nav ticks", &err)

		out := CompactNavTicks{
			Runs: []int{},
		}
		haveRun := false
		var runStart, runItem, runCount int
		for rows.Next() {
			var id string
			var turnIndex, itemIndex int
			if err := rows.Scan(&id, &turnIndex, &itemIndex); err != nil {
				return CompactNavTicks{}, fmt.Errorf("store: scan compact nav tick on thread %s: %w", threadID, err)
			}
			if out.FirstItemID == "" {
				out.FirstItemID = id
			}
			out.LastItemID = id
			if haveRun && turnIndex == runStart+runCount && itemIndex == runItem {
				runCount++
				continue
			}
			if haveRun {
				out.Runs = append(out.Runs, runStart, runItem, runCount)
			}
			runStart, runItem, runCount = turnIndex, itemIndex, 1
			haveRun = true
		}
		if err := rows.Err(); err != nil {
			return CompactNavTicks{}, fmt.Errorf("store: list compact nav ticks on thread %s: %w", threadID, err)
		}
		if haveRun {
			out.Runs = append(out.Runs, runStart, runItem, runCount)
		}
		return out, nil
	})
}

// ListThreadUserMessageTicks returns every message the person wrote in the
// thread, oldest first: reader-authored rows less the agents' messages
// (personMessageFilterFor). Backs the message-nav rail, whose ticks
// cover the WHOLE thread rather than the loaded window — three tiny
// columns per row, so even a very long thread's list is a few KB.
//
// It runs on every thread switch, so it walks the partial index
// idx_items_user_text (v73) through the physical timeline arms rather
// than sorting the thread's whole row set behind the view: 17,816 pages
// / 17 ms became 736 / 1-3 ms on a 67k-item thread. Its cost still grows
// with the thread, so it takes a history read slot.
func (s *Store) ListThreadUserMessageTicks(threadID string, selection TimelineSelection) ([]UserMessageTick, error) {
	return historyReadSnapshot(context.Background(), s, "user message ticks", func(q sqlQueryer) (_ []UserMessageTick, err error) {
		scope, err := s.resolveTimelineScope(q, threadID, selection)
		if err != nil {
			return nil, err
		}
		filter, filterArgs := navRailTickFilter(scope)

		sql, args, err := timelineArms(q, threadID, timelineSelection{
			Columns: func(string, string) string {
				return `items.id AS id, items.turn_index AS turn_index, items.item_index AS item_index`
			},
			Where: filter, WhereArgs: filterArgs,
			OrderBy: "turn_index ASC, item_index ASC",
		})
		if err != nil {
			return nil, err
		}
		rows, err := q.Query(sql, args...)
		if err != nil {
			return nil, fmt.Errorf("store: list user message ticks on thread %s: %w", threadID, err)
		}
		defer closeRows(rows, "store: list user message ticks", &err)
		ticks := []UserMessageTick{}
		for rows.Next() {
			var t UserMessageTick
			if err := rows.Scan(&t.ID, &t.TurnIndex, &t.ItemIndex); err != nil {
				return nil, fmt.Errorf("store: scan user message tick on thread %s: %w", threadID, err)
			}
			ticks = append(ticks, t)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("store: list user message ticks on thread %s: %w", threadID, err)
		}
		return ticks, nil
	})
}

// UserMessageHistoryEntry is one composer history-recall entry: a
// reader-authored user message's full text plus its position, so the
// frontend can merge the loaded window's live rows (optimistic sends
// included) over the store's baseline the way the nav rail merges ticks.
type UserMessageHistoryEntry struct {
	ID        string `json:"id"`
	TurnIndex int    `json:"turnIndex"`
	ItemIndex int    `json:"itemIndex"`
	Summary   string `json:"summary"`
}

// ListThreadUserMessageHistory returns the thread's newest messages the
// person wrote (personMessageFilterFor), newest first, capped at limit. Backs the composer's
// ArrowUp history recall, which needs the FULL text — a recalled message
// is re-sent verbatim, so unlike the turn-preview read nothing here is
// rune-capped. Wire-only injections and subagent child prompts are
// excluded by the shared predicate. Like the ticks read it walks
// idx_items_user_text through the physical timeline arms, so the LIMIT
// stops the local read instead of trimming a fully sorted thread. An
// imported arm reads each chunk back to its newest user message, so the
// read takes a history read slot.
//
// A non-positive limit returns no rows.
func (s *Store) ListThreadUserMessageHistory(threadID string, limit int) ([]UserMessageHistoryEntry, error) {
	if limit <= 0 {
		return []UserMessageHistoryEntry{}, nil
	}
	return historyReadSnapshot(context.Background(), s, "user message history", func(q sqlQueryer) (_ []UserMessageHistoryEntry, err error) {
		sql, args, err := timelineArms(q, threadID, timelineSelection{
			Columns: func(string, string) string {
				return `items.id AS id, items.turn_index AS turn_index,
				        items.item_index AS item_index, items.summary AS summary`
			},
			Where:   personMessageFilterFor("items."),
			OrderBy: "turn_index DESC, item_index DESC",
			Limit:   limit,
		})
		if err != nil {
			return nil, err
		}
		rows, err := q.Query(sql, args...)
		if err != nil {
			return nil, fmt.Errorf("store: list user message history on thread %s: %w", threadID, err)
		}
		defer closeRows(rows, "store: list user message history", &err)
		entries := []UserMessageHistoryEntry{}
		for rows.Next() {
			var e UserMessageHistoryEntry
			if err := rows.Scan(&e.ID, &e.TurnIndex, &e.ItemIndex, &e.Summary); err != nil {
				return nil, fmt.Errorf("store: scan user message history row on thread %s: %w", threadID, err)
			}
			entries = append(entries, e)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("store: list user message history on thread %s: %w", threadID, err)
		}
		return entries, nil
	})
}

// LatestHumanUserText returns the newest user message of a thread that no
// agent wrote, and false when the thread has none.
//
// It is what the agent thread tools quote in a request footer, so the
// receiving thread can see what the person behind the sender last asked
// for. Rows an agent wrote are excluded by `meta.origin`, the same key the
// attribution chip renders from, so a chain of agent-to-agent messages
// never quotes another agent back at itself. Wire-only injections and
// subagent prompts are already excluded by the shared predicate. Like
// the composer recall, an imported arm reads each chunk back to its
// newest such message, so the read takes a history read slot.
func (s *Store) LatestHumanUserText(threadID string) (string, bool, error) {
	type latest struct {
		summary string
		found   bool
	}
	value, err := historyReadSnapshot(context.Background(), s, "latest human user text", func(q sqlQueryer) (latest, error) {
		query, args, err := timelineArms(q, threadID, timelineSelection{
			Columns: func(string, string) string {
				return `items.summary AS summary, items.turn_index AS turn_index, items.item_index AS item_index`
			},
			Where: readerAuthoredUserTextFilterFor("items.") +
				` AND COALESCE(CASE WHEN json_valid(items.meta) THEN json_extract(items.meta, '$.origin') END, '') = ''`,
			OrderBy: "turn_index DESC, item_index DESC",
			Limit:   1,
		})
		if err != nil {
			return latest{}, err
		}
		var summary string
		var turnIndex, itemIndex int
		err = q.QueryRow(query, args...).Scan(&summary, &turnIndex, &itemIndex)
		if errors.Is(err, sql.ErrNoRows) {
			return latest{}, nil
		}
		if err != nil {
			return latest{}, fmt.Errorf("store: latest human user text on thread %s: %w", threadID, err)
		}
		return latest{summary, true}, nil
	})
	return value.summary, value.found, err
}

// LatestHumanUserMessageAt returns when the newest user message of a thread
// that no agent wrote was created, in unix milliseconds, and false when the
// thread has none. The rows are LatestHumanUserText's. The merged-PR
// worktree cleanup reads it to leave a worktree alone when the user kept
// working in the thread after the merge.
func (s *Store) LatestHumanUserMessageAt(threadID string) (int64, bool, error) {
	type latest struct {
		createdAt int64
		found     bool
	}
	value, err := historyReadSnapshot(context.Background(), s, "latest human user message time", func(q sqlQueryer) (latest, error) {
		query, args, err := timelineArms(q, threadID, timelineSelection{
			Columns: func(string, string) string {
				return `items.created_at AS created_at, items.turn_index AS turn_index, items.item_index AS item_index`
			},
			Where: readerAuthoredUserTextFilterFor("items.") +
				` AND COALESCE(CASE WHEN json_valid(items.meta) THEN json_extract(items.meta, '$.origin') END, '') = ''`,
			OrderBy: "turn_index DESC, item_index DESC",
			Limit:   1,
		})
		if err != nil {
			return latest{}, err
		}
		var createdAt int64
		var turnIndex, itemIndex int
		err = q.QueryRow(query, args...).Scan(&createdAt, &turnIndex, &itemIndex)
		if errors.Is(err, sql.ErrNoRows) {
			return latest{}, nil
		}
		if err != nil {
			return latest{}, fmt.Errorf("store: latest human user message time on thread %s: %w", threadID, err)
		}
		return latest{createdAt, true}, nil
	})
	return value.createdAt, value.found, err
}

func (s *Store) GetThreadItem(threadID, id string) (Item, bool, error) {
	return s.getThreadItem(s.reader(), threadID, id)
}

// getThreadItem is GetThreadItem against a caller-chosen queryer, so a
// window read that must be attested by stamps from the same transaction
// can resolve its anchor inside that transaction too.
//
// The selection is the id itself: the hydrator resolves it through each
// arm's id index and returns nothing when the thread has no such row.
func (s *Store) getThreadItem(q sqlQueryer, threadID, id string) (Item, bool, error) {
	item, found, err := queryOneHydratedTimelineItem(q, threadID, fixedIDSelection(`SELECT ? AS id`, id))
	if err != nil {
		return Item{}, false, fmt.Errorf("store: get item %s on thread %s: %w", id, threadID, err)
	}
	return item, found, nil
}

// FindNotificationItemByTaskID returns the newest notification row whose
// meta.task_id matches taskID. Claude task_notification rows use this to let
// later task terminals attach the durable output_file payload without treating
// the notification itself as lifecycle state.
func (s *Store) FindNotificationItemByTaskID(threadID, taskID string) (Item, bool, error) {
	if taskID == "" {
		return Item{}, false, nil
	}
	// The order is applied after the keyed arms: ordered arms would let the
	// planner walk the thread's ordering index newest-first probing meta
	// per row instead of using the narrow partial expression index (13ms
	// vs 0.04ms on a 38k-item thread).
	selection, err := timelineKeyedIDSelection(s.reader(), threadID,
		"items.turn_index AS turn_index, items.item_index AS item_index",
		"items.kind = 'notification' AND json_extract(items.meta, '$.task_id') = ?", []any{taskID},
		"turn_index DESC, item_index DESC", 1)
	if err != nil {
		return Item{}, false, err
	}
	item, found, err := queryOneHydratedTimelineItem(s.reader(), threadID, selection)
	if err != nil {
		return Item{}, false, fmt.Errorf("store: find notification by task_id %s: %w", taskID, err)
	}
	return item, found, nil
}

// threadTitleContextSummaryTail / threadTitleContextSummaryHead bound
// the TEXT the two statements below hydrate, so a thread of 200 rows ×
// 100KB summaries cannot pull tens of megabytes through the read pool
// to render an 8k prompt.
//
// Both are character counts (SQLite's `substr` counts characters, so a
// slice of N characters is at least N bytes) measured against the
// formatter's BYTE budgets, which is what makes them safe over-reads
// rather than silent truncation:
//   - the window rows keep their TAIL, because the formatter windows
//     newest-first inside an 8_000-byte budget, so the last 8192
//     characters always cover everything it can reach;
//   - the earliest-user row keeps its HEAD, because the pin keeps a
//     message's PREFIX under a 2_000-byte cap.
const (
	threadTitleContextSummaryTail = 8192
	threadTitleContextSummaryHead = 2048
)

// ThreadTitleContextItems returns the conversation rows a thread-title
// regeneration reads: top-level (empty `parent_id`) `user_text` and
// `assistant_text` items, oldest-first, hydrated WITHOUT the payload
// join — Summary carries the text for both kinds, and the caller
// renders nothing else.
//
// The read is bounded in BOTH dimensions. Rows: the window is the
// NEWEST `limit`, because where a thread ended up is what a re-title is
// asking about, and the thread's EARLIEST top-level user row is added
// back when it fell outside that window (a long thread whose first ask
// scrolled out would be re-titled after its latest tangent). Bytes:
// every summary is sliced in SQL to the span the formatter can reach,
// and only USER rows carry their meta — attachment names are the one
// thing read out of it, while an assistant row's meta can carry large
// derived blobs.
//
// The second return reports whether the row window EXCLUDED at least
// one matching row. The formatter needs it: a 201-message thread of
// short messages fits the character budget whole, and rendering it as a
// seamless transcript would tell the model nothing was dropped.
//
// A non-positive limit returns no rows.
func (s *Store) ThreadTitleContextItems(threadID string, limit int) ([]Item, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	// One read snapshot for both statements, so the window and the
	// earliest-user row describe one instant.
	type titleContext struct {
		items   []Item
		dropped bool
	}
	value, err := historyReadSnapshot(context.Background(), s, "thread title context", func(q sqlQueryer) (titleContext, error) {
		items, dropped, err := threadTitleContextItems(q, threadID, limit)
		return titleContext{items, dropped}, err
	})
	return value.items, value.dropped, err
}

// threadTitleContextWindow selects the newest limit+1 asks and answers
// (outputRowSQL) by kind and position alone, so every arm walks a covering
// top-level index.
func threadTitleContextWindow(limit int) timelineSelection {
	return timelineSelection{
		Columns: func(threadIDExpr, _ string) string {
			return `items.id AS id, ` + threadIDExpr + ` AS thread_id, items.kind AS kind,
			        items.turn_index AS turn_index, items.item_index AS item_index`
		},
		RowIDs: true,
		Where: mainTimelineFilterFor("items.") + `
		   AND (items.kind = 'user_text' OR (` + outputRowSQL(armPostsByRowID) + `))`,
		OrderBy: "turn_index DESC, item_index DESC",
		Limit:   limit + 1,
	}
}

func threadTitleContextItems(q sqlQueryer, threadID string, limit int) ([]Item, bool, error) {
	// The window walks the covering top-level indexes by kind and position
	// and reads the rest of each row it keeps by rowid. The select lists
	// below follow itemColumnsSansPayload's column ORDER because
	// scanItemRowSansPayload scans positionally: a column added there must
	// be added here too, in the same place.
	//
	// One row past the window: its arrival is what proves rows were
	// dropped, and it is discarded immediately after.
	windowSQL, windowArgs, err := timelineArms(q, threadID, threadTitleContextWindow(limit))
	if err != nil {
		return nil, false, err
	}
	windowRows, err := q.Query(locatedRowsSQL(`w.id, w.thread_id, w.turn_index, w.item_index,
		       w.kind, `+locatedColumn("role")+`, `+locatedColumn("status")+`,
		       substr(`+locatedColumn("summary")+`, -`+strconv.Itoa(threadTitleContextSummaryTail)+`),
		       COALESCE(`+locatedColumn("payload_id")+`, ''),
		       `+locatedColumn("parent_id")+`, `+locatedColumn("is_background")+`, `+locatedColumn("completion_of")+`,
		       `+locatedColumn("tool_name")+`, `+locatedColumn("decision")+`,
		       CASE WHEN w.kind = 'user_text' THEN `+locatedColumn("meta")+` ELSE '' END,
		       COALESCE(local.posts, 0),
		       `+locatedColumn("created_at")+`, `+locatedColumn("updated_at")+`,
		       `+locatedRevSQL, windowSQL, "DESC"), windowArgs...)
	if err != nil {
		return nil, false, fmt.Errorf("store: thread title context items for %s: %w", threadID, err)
	}
	items, err := scanThreadTitleContextItems(windowRows)
	if err != nil {
		return nil, false, fmt.Errorf("store: thread title context items for %s: %w", threadID, err)
	}
	dropped := false
	if len(items) > limit {
		dropped = true
		items = items[:limit]
	}
	slices.Reverse(items)

	// Known accepted edge: a FIRST user message longer than the window's
	// summary slice that sits INSIDE the row window is served from its
	// tail rather than its head. The formatter tail-cuts that shape
	// itself once it overruns, so the pin is the only place the
	// difference could show, and it only shows for a thread whose opening
	// message is both enormous and still in the newest-N rows.
	earliestSQL, earliestArgs, err := timelineArms(q, threadID, timelineSelection{
		Columns: func(threadIDExpr, revExpr string) string {
			return `items.id, ` + threadIDExpr + ` AS thread_id,
			        items.turn_index AS turn_index, items.item_index AS item_index,
			        items.kind, items.role, items.status,
			        substr(items.summary, 1, ` + strconv.Itoa(threadTitleContextSummaryHead) + `),
			        COALESCE(items.payload_id, ''),
			        items.parent_id, items.is_background, items.completion_of,
			        items.tool_name, items.decision, items.meta, ` + armPosts + `,
			        items.created_at, items.updated_at,
			        ` + revExpr
		},
		// `parent_id = '' AND kind = 'user_text'` is also what lets this
		// one use the partial idx_items_user_text.
		Where: topLevelItemsFilterFor("items.") + `
		   AND items.kind = 'user_text'`,
		OrderBy: "turn_index ASC, item_index ASC",
		Limit:   1,
	})
	if err != nil {
		return nil, false, err
	}
	earliestRows, err := q.Query(earliestSQL, earliestArgs...)
	if err != nil {
		return nil, false, fmt.Errorf("store: earliest thread title context item for %s: %w", threadID, err)
	}
	earliest, err := scanThreadTitleContextItems(earliestRows)
	if err != nil {
		return nil, false, fmt.Errorf("store: earliest thread title context item for %s: %w", threadID, err)
	}
	if len(earliest) == 0 || threadTitleContextWindowHolds(items, earliest[0]) {
		return items, dropped, nil
	}
	return append(earliest, items...), dropped, nil
}

// scanThreadTitleContextItems drains one of the two statements above.
// The scan loop is all they share — the statements themselves are
// written out in full, because their projections differ.
func scanThreadTitleContextItems(rows *sql.Rows) (_ []Item, err error) {
	defer closeRows(rows, "store: scan thread title context items", &err)

	var items []Item
	for rows.Next() {
		item, err := scanItemRowSansPayload(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// threadTitleContextWindowHolds reports whether the newest-rows window
// already contains the row at candidate's position. The window is every
// matching row at or after its oldest member, so the position compare
// is exact.
func threadTitleContextWindowHolds(window []Item, candidate Item) bool {
	if len(window) == 0 {
		return false
	}
	oldest := window[0]
	if candidate.TurnIndex != oldest.TurnIndex {
		return candidate.TurnIndex > oldest.TurnIndex
	}
	return candidate.ItemIndex >= oldest.ItemIndex
}

func (s *Store) HasMatchingSystemItem(threadID string, turnIndex int, kind, parentID, summary string) (bool, error) {
	var exists int
	query, args, err := timelineArms(s.reader(), threadID, timelineSelection{
		Columns: func(string, string) string { return "1" },
		Turn:    boundInt, TurnArgs: []any{turnIndex},
		Where: `items.kind = ` + boundText + `
			   AND items.role = 'system'
			   AND items.parent_id = ` + boundText + `
			   AND items.summary = ?`,
		WhereArgs: []any{kind, parentID, summary},
	})
	if err != nil {
		return false, err
	}
	err = s.reader().QueryRow(`SELECT EXISTS(`+query+`)`, args...).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("store: matching system item for thread %s turn %d: %w", threadID, turnIndex, err)
	}
	return exists != 0, nil
}

// MaxItemIndexForTurn returns the highest item_index currently persisted
// for (threadID, turnIndex), with ok=false when the turn holds no items.
// The echo handler uses it to stamp a promoted row's provider-order
// boundary: every row at or below this index existed before the echo, so
// it precedes the queued message in the provider transcript.
func (s *Store) MaxItemIndexForTurn(threadID string, turnIndex int) (int, bool, error) {
	maxIndex, err := turnItemIndexBound(s.reader(), maxTurnItemIndexSQL, threadID, turnIndex)
	if err != nil {
		return 0, false, fmt.Errorf("store: max item index: %w", err)
	}
	if !maxIndex.Valid {
		return 0, false, nil
	}
	return int(maxIndex.Int64), true, nil
}

// ListUnclaimedProviderQueuedUserItemIDs returns the ids of this thread's
// `user_text` rows whose message the PROVIDER's own queue took ownership of
// (`itemmeta.IsProviderQueued`: a Codex `thread/queue/add` on an app-server
// >= 0.148, which an earlier version made) and that no provider echo has
// claimed yet.
//
// The pair of conditions is the whole definition of "still with the provider":
// the marker is permanent by design (nothing clears it when the message
// eventually runs), so the row is only outstanding while it also carries no
// `provider_item_id` — the key triage stamps when the dispatched turn's
// `userMessage` echo lands on it.
//
// Ordered by timeline position so a caller reporting them names them in the
// order the provider will run them.
func (s *Store) ListUnclaimedProviderQueuedUserItemIDs(threadID string) (_ []string, err error) {
	rows, err := s.reader().Query(
		`SELECT id FROM items
		  WHERE thread_id = ?
		    AND kind = 'user_text'
		    AND COALESCE(json_extract(meta, '$.providerQueued'), 0) != 0
		    AND COALESCE(json_extract(meta, '$.provider_item_id'), '') = ''
		  ORDER BY turn_index, item_index`,
		threadID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list provider-queued user rows for thread %s: %w", threadID, err)
	}
	defer closeRows(rows, "store: list provider-queued user rows", &err)
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: scan provider-queued user row for thread %s: %w", threadID, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate provider-queued user rows for thread %s: %w", threadID, err)
	}
	return ids, nil
}
