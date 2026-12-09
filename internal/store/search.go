package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ThreadMessageHit is one hit from a message search. The result set is
// designed for an interactive UI: it pairs the thread's display title with the
// specific item's kind + summary so users can jump directly to the matching
// turn.
type ThreadMessageHit struct {
	OwnershipEpoch int64  `json:"ownershipEpoch"`
	ThreadID       string `json:"threadId"`
	ThreadTitle    string `json:"threadTitle"`
	Provider       string `json:"provider"`
	ItemID         string `json:"itemId"`
	TurnIndex      int    `json:"turnIndex"`
	// ItemIndex with TurnIndex is the item's timeline coordinate, so a
	// reader's position orders against a hit.
	ItemIndex int    `json:"itemIndex"`
	ItemKind  string `json:"itemKind"`
	ItemRole  string `json:"itemRole"`
	// Summary is the item's stored summary field. The frontend can highlight
	// the query within it.
	Summary string `json:"summary"`
	// MatchType reports whether the hit came from the thread title or from
	// a specific item's summary. Both are bundled into one result set so
	// callers can render a unified list.
	MatchType string `json:"matchType"` // "title" or "item"
}

// SearchThreadMessages returns hits that match the query across thread titles
// and item summaries. Matching is ASCII case-insensitive substring via
// SQLite's LOWER + LIKE over every timeline row kind. The search modal
// highlights by the same rule (likePattern; frontend utils/highlight.ts
// searchHighlightSegments), held to it by searchVectors.json. The
// thread_search FTS5 index cannot serve it without changing results: its
// unicode61 tokens match words, not infixes, fold non-ASCII case, and cover
// only user, assistant and tool rows. Moving off the scan changes the rule
// on both sides.
//
// limit caps the total number of hits returned. Zero or negative is treated
// as an unbounded search (callers should always pass a small positive int
// in production; tests may leave it at zero to validate exhaustive scans).
//
// Title hits and item hits are computed by two SEPARATE bounded queries and
// then merged title-first. This is deliberate: a single LEFT JOIN labels every
// item of a title-matching thread as a 'title' row, so a busy titled thread
// (more items than the limit) would fill the entire result window and starve
// out item-summary matches in other threads.
//
// Titles still rank first — a matching title is a stronger signal of intent
// than a stray word in a long message — but mergeTitleFirst reserves a share
// of the limit for item hits, so a query that ALSO matches many thread titles
// can't hide every message-body match (the same starvation, one level up).
// Within each kind, titles are most-recently-active first, items newest-first.
//
// Deleted threads are naturally excluded: the item query inner-joins threads,
// and the FK cascade removes a thread's items when it is deleted, so no orphan
// hits can surface.
//
// It reads every thread's history, so it takes a history read slot.
func (s *Store) SearchThreadMessages(query string, limit int) ([]ThreadMessageHit, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}
	pattern := likePattern(trimmed)
	return historyReadSnapshot(context.Background(), s, "search threads", func(q sqlQueryer) ([]ThreadMessageHit, error) {
		titleHits, err := searchTitleHits(q, pattern, s.assistantHiddenSQL("owned_threads.id"), limit)
		if err != nil {
			return nil, err
		}
		itemHits, err := searchGlobalItemHits(q, pattern, s.assistantHiddenSQL("t.id"), limit)
		if err != nil {
			return nil, err
		}
		return mergeTitleFirst(titleHits, itemHits, limit), nil
	})
}

// ThreadFindSince is the read a thread find answer made and the state of
// the transcript it read. A refresh passes it back to re-read only what
// changed; the read is incremental only when it is the same read of a
// later state.
type ThreadFindSince struct {
	ThreadID string `json:"threadId"`
	// Needle is the query's loose form (findNeedle).
	Needle string `json:"needle"`
	// Selection is the transcript read, as resolved.
	Selection TimelineSelection `json:"selection"`
	Limit     int               `json:"limit"`
	// Capped is set when the answer stopped at its limit: the rows after
	// it are unknown, so a refresh reads in full.
	Capped bool `json:"capped"`
	// Generation is the store's replica generation, which a restore
	// re-mints.
	Generation string `json:"generation"`
	// Rev and Epoch are the thread's history_rev and history_epoch.
	Rev   int64 `json:"rev"`
	Epoch int64 `json:"epoch"`
	// ImportChunks and ImportOrder are the count and the last order of the
	// imported history chunks the thread reads.
	ImportChunks int64 `json:"importChunks"`
	ImportOrder  int64 `json:"importOrder"`
}

// ThreadFindAnswer is a thread find read: the rows of one transcript that
// may hold a match, as timeline pages serve them. The frontend decides
// which hold one, and where, by the find rule over each row's find text.
type ThreadFindAnswer struct {
	// Since is the state the answer read.
	Since ThreadFindSince `json:"since"`
	// Incremental is set when the answer holds only what changed after
	// the state the caller passed.
	Incremental bool `json:"incremental"`
	// Items are candidate rows in document order: every one of the
	// transcript's, or of an incremental answer the changed ones.
	Items []Item `json:"items"`
	// Changed are the ids of every row an incremental answer re-read,
	// whether it is a candidate now or not. A row among them that Items
	// does not hold is no longer a candidate.
	Changed []string `json:"changed"`
	// Capped is set when a full answer stopped at its limit with more
	// candidates after it.
	Capped bool `json:"capped"`
}

// SearchThreadItems returns the candidate rows of one thread transcript for
// its find bar, in document order (oldest turn/item first), so the bar can
// step through the matches top to bottom. A candidate's stored candidate
// text holds the query's loose form (find_candidate.go); a query with no
// letter or digit has no loose form, so every row is a candidate and the
// limit decides. It never matches thread titles: the caller already knows
// which thread it is searching.
//
// selection names the transcript searched, with the rows the timeline shows
// for it: the zero value is the main transcript's visible top-level rows, a
// scope root its agent's direct children (resolved to the canonical root as
// timeline pages resolve it).
//
// The rows are the timeline's physical arms, each walked in document order
// by its own index and merged, so a read stops at its limit instead of
// sorting every match (timeline_arms.go).
//
// since, when it is the state of an earlier uncapped answer to the same
// query, selection and limit, makes the read incremental: it re-reads the
// thread's own rows whose revision is at or after that answer's, by
// idx_items_thread_rev, so its cost follows what changed. A write stamps
// every row whose read it changes (history_rev_triggers.go), the contract
// timeline page refreshes read by too. Imported history and the rows a
// fork inherits never change. A delete or move (history_epoch), a restore,
// a change of imported history, or more changed rows than limit answers in
// full instead.
//
// limit caps the number of rows; zero or negative means unbounded. The
// read runs on ctx, so a cancelled call stops it, and it takes a history
// read slot.
//
// A query is one line, as the find bar's input holds it; one with a line
// break is refused, since the candidate text holds a match only within a
// line (find_candidate.go).
func (s *Store) SearchThreadItems(ctx context.Context, threadID, query string, selection TimelineSelection, limit int, since *ThreadFindSince) (ThreadFindAnswer, error) {
	if err := s.CheckForkReady(threadID); err != nil {
		return ThreadFindAnswer{}, err
	}
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ThreadFindAnswer{Items: []Item{}, Changed: []string{}}, nil
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return ThreadFindAnswer{}, errors.New("store: search thread items: the query spans lines")
	}
	needle := findNeedle(trimmed)
	limit = max(limit, 0)
	return historyReadSnapshot(ctx, s, "search thread items", func(q sqlQueryer) (ThreadFindAnswer, error) {
		answer := ThreadFindAnswer{Items: []Item{}, Changed: []string{}}
		state, found, err := threadFindState(q, threadID)
		if err != nil || !found {
			return answer, err
		}
		scope, err := s.resolveTimelineScope(q, threadID, selection)
		if err != nil {
			return answer, err
		}
		state.ThreadID, state.Needle, state.Selection, state.Limit = threadID, needle, scope.selection, limit
		answer.Since = state
		filter, filterArgs := threadFindFilter(scope, needle)
		if since != nil && !since.Capped && since.ThreadID == state.ThreadID && since.Needle == state.Needle &&
			since.Selection == state.Selection && since.Limit == state.Limit &&
			since.Generation == state.Generation && since.Epoch == state.Epoch &&
			since.ImportChunks == state.ImportChunks && since.ImportOrder == state.ImportOrder && since.Rev <= state.Rev {
			changed, hits, ok, err := threadFindChanged(q, threadID, filter, filterArgs, since.Rev, limit)
			if err != nil {
				return answer, err
			}
			if ok {
				answer.Incremental = true
				answer.Changed = changed
				if len(hits) == 0 {
					return answer, nil
				}
				items, err := s.hydratePageItems(q, threadID, hits)
				if err != nil {
					return answer, fmt.Errorf("store: search thread items: %w", err)
				}
				answer.Items = items
				return answer, nil
			}
		}
		sel := threadFindSelection(filter, filterArgs, limit)
		ids, err := timelineIDSelection(q, threadID, sel)
		if err != nil {
			return answer, fmt.Errorf("store: search thread items: %w", err)
		}
		items, err := s.querySelectedPagedItems(q, threadID, ids)
		if err != nil {
			return answer, fmt.Errorf("store: search thread items: %w", err)
		}
		if limit > 0 && len(items) > limit {
			items, answer.Capped = items[:limit], true
		}
		answer.Since.Capped = answer.Capped
		answer.Items = items
		return answer, nil
	})
}

// threadFindState reads the state a find answer describes, in the read's
// snapshot. found is false for a thread this store does not own.
func threadFindState(q sqlQueryer, threadID string) (ThreadFindSince, bool, error) {
	var state ThreadFindSince
	if err := q.QueryRow(
		`SELECT history_rev, history_epoch FROM owned_threads WHERE id = ?`, threadID,
	).Scan(&state.Rev, &state.Epoch); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return state, false, nil
		}
		return state, false, fmt.Errorf("store: search thread items: read thread: %w", err)
	}
	if err := q.QueryRow(
		`SELECT COUNT(*), COALESCE(MAX(chunk_order), -1) FROM thread_import_chunks WHERE thread_id = ?`, threadID,
	).Scan(&state.ImportChunks, &state.ImportOrder); err != nil {
		return state, false, fmt.Errorf("store: search thread items: read imported history: %w", err)
	}
	identity, err := identityFrom(q)
	if err != nil {
		return state, false, err
	}
	state.Generation = identity.ReplicaGeneration
	return state, true, nil
}

// threadFindFilter is the condition that a row of alias `items` is a
// candidate in scope: in the transcript, and its candidate text holds the
// loose needle (findMatchSQL), or any row for an empty needle.
func threadFindFilter(scope timelineScope, needle string) (string, []any) {
	filter, args := scope.filter("items.")
	if needle == "" {
		return filter, args
	}
	return filter + ` AND ` + findMatchSQL("items.", boundText), append(args, needle, needle)
}

// threadFindSelection selects the candidates filter admits, in document
// order, cut one past limit (zero for none) so the read knows whether it
// was capped. The scope narrows to one thread's rows by index before the
// candidate text is read.
func threadFindSelection(filter string, args []any, limit int) timelineSelection {
	sel := timelineSelection{
		Where:     filter,
		WhereArgs: args,
		OrderBy:   "turn_index ASC, item_index ASC",
	}
	if limit > 0 {
		sel.Limit = limit + 1
	}
	return sel
}

// threadFindChangedSQL lists the thread's own rows at or after a revision,
// and which of them filter admits. A row written under a bulk load carries
// the revision its load started at, which is never before the revision a
// read saw before the load, so `>=` holds it.
func threadFindChangedSQL(filter string, limit int) string {
	sql := `SELECT items.id, CASE WHEN ` + filter + ` THEN 1 ELSE 0 END
	  FROM items INDEXED BY idx_items_thread_rev
	 WHERE items.thread_id = ? AND items.rev >= ?`
	if limit > 0 {
		sql += ` LIMIT ` + strconv.Itoa(limit+1)
	}
	return sql
}

// threadFindChanged reads the changed rows of an incremental answer: every
// own row at or after rev, and the candidates among them. ok is false when
// more than limit changed.
func threadFindChanged(q sqlQueryer, threadID, filter string, filterArgs []any, rev int64, limit int) ([]string, []string, bool, error) {
	args := append(append([]any{}, filterArgs...), threadID, rev)
	rows, err := q.Query(threadFindChangedSQL(filter, limit), args...)
	if err != nil {
		return nil, nil, false, fmt.Errorf("store: search thread items: read changed rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	changed, hits := []string{}, []string{}
	for rows.Next() {
		var id string
		var hit int
		if err := rows.Scan(&id, &hit); err != nil {
			return nil, nil, false, fmt.Errorf("store: search thread items: scan changed row: %w", err)
		}
		changed = append(changed, id)
		if hit == 1 {
			hits = append(hits, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, fmt.Errorf("store: search thread items: read changed rows: %w", err)
	}
	if limit > 0 && len(changed) > limit {
		return nil, nil, false, nil
	}
	return changed, hits, true, nil
}

// searchTitleHits returns one hit per thread whose title matches — no per-item
// fan-out. Most-recently-active threads first. paused is the assistants
// filter (assistantHiddenSQL): a thread under an assistant is no hit while
// assistants are off.
func searchTitleHits(q sqlQueryer, pattern, paused string, limit int) ([]ThreadMessageHit, error) {
	rows, err := q.Query(`
		SELECT id, title, provider, ownership_epoch
		FROM owned_threads
		WHERE fork_preparing = 0 AND LOWER(title) LIKE `+boundText+` ESCAPE '\' AND `+hiddenThreadModesSQL("mode")+` AND `+paused+`
		ORDER BY updated_at DESC
		`+limitSuffix(limit),
		pattern,
	)
	if err != nil {
		return nil, fmt.Errorf("store: search thread titles: %w", err)
	}
	defer rows.Close()

	var hits []ThreadMessageHit
	for rows.Next() {
		var h ThreadMessageHit
		if err := rows.Scan(&h.ThreadID, &h.ThreadTitle, &h.Provider, &h.OwnershipEpoch); err != nil {
			return nil, fmt.Errorf("store: scan title hit: %w", err)
		}
		h.MatchType = "title"
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// mergeTitleFirst combines title and item hits into one list capped at limit.
// Titles lead, but a share of the limit (up to half) is reserved for item hits
// whenever both kinds are present, so a query that matches many thread titles
// still surfaces message-body matches instead of filling the whole window with
// titles. When one kind is sparse the other reclaims the slack. A non-positive
// limit returns everything.
func mergeTitleFirst(titleHits, itemHits []ThreadMessageHit, limit int) []ThreadMessageHit {
	if limit > 0 && len(titleHits)+len(itemHits) > limit {
		itemReserve := min(len(itemHits), limit/2)
		titleBudget := limit - itemReserve
		if len(titleHits) > titleBudget {
			titleHits = titleHits[:titleBudget]
		}
		itemBudget := limit - len(titleHits)
		if len(itemHits) > itemBudget {
			itemHits = itemHits[:itemBudget]
		}
	}
	merged := make([]ThreadMessageHit, 0, len(titleHits)+len(itemHits))
	merged = append(merged, titleHits...)
	merged = append(merged, itemHits...)
	return merged
}

// globalItemCandidatesSQL selects the ranked (thread, source, rowid) candidates
// for searchGlobalItemHits without carrying i.summary into any temporary index
// or ORDER BY sorter. Querying the four logical timeline arms directly from
// eligible_threads also avoids SQLite building an automatic covering index over
// timeline_items and skips scanning items / import_history_items for fork or
// import arms when no forks or import chunks exist.
func globalItemCandidatesSQL(paused string, limit int) string {
	pat := textParam("?1")
	return `
		WITH eligible_threads AS MATERIALIZED (
			SELECT t.id, t.title, t.provider, t.ownership_epoch
			FROM owned_threads t
			WHERE t.fork_preparing = 0 AND ` + hiddenThreadModesSQL("t.mode") + ` AND ` + paused + `
		)
		SELECT thread_id, title, provider, ownership_epoch, src, src_rowid
		FROM (
			SELECT t.id AS thread_id, t.title AS title, t.provider AS provider, t.ownership_epoch AS ownership_epoch,
				0 AS src, i.rowid AS src_rowid, i.created_at AS created_at
			FROM eligible_threads t
			CROSS JOIN items i ON i.thread_id = t.id
			WHERE LOWER(i.summary) LIKE ` + pat + ` ESCAPE '\'
			UNION ALL
			SELECT t.id AS thread_id, t.title AS title, t.provider AS provider, t.ownership_epoch AS ownership_epoch,
				1 AS src, i.rowid AS src_rowid, i.created_at AS created_at
			FROM eligible_threads t
			CROSS JOIN thread_import_chunks refs ON refs.thread_id = t.id
			CROSS JOIN import_history_items i ON i.chunk_id = refs.chunk_id
			WHERE LOWER(i.summary) LIKE ` + pat + ` ESCAPE '\'
				AND NOT EXISTS (
					SELECT 1 FROM thread_import_item_overrides o
					WHERE o.thread_id = refs.thread_id AND o.item_id = i.id
				)
			UNION ALL
			SELECT t.id AS thread_id, t.title AS title, t.provider AS provider, t.ownership_epoch AS ownership_epoch,
				0 AS src, i.rowid AS src_rowid, i.created_at AS created_at
			FROM eligible_threads t
			CROSS JOIN thread_fork_lineage l ON l.thread_id = t.id
			CROSS JOIN items i ON i.thread_id = l.ancestor_id
			WHERE (i.turn_index, i.item_index) < (l.cut_turn_index, l.cut_item_index)
				AND LOWER(i.summary) LIKE ` + pat + ` ESCAPE '\'
				AND NOT EXISTS (
					SELECT 1 FROM thread_fork_hidden hidden
					WHERE hidden.thread_id = l.thread_id AND hidden.item_id = i.id
				)
				AND NOT EXISTS (
					SELECT 1 FROM thread_fork_lineage nearer
					JOIN thread_fork_hidden hidden ON hidden.thread_id = nearer.ancestor_id AND hidden.item_id = i.id
					WHERE nearer.thread_id = l.thread_id AND nearer.depth < l.depth
				)
			UNION ALL
			SELECT t.id AS thread_id, t.title AS title, t.provider AS provider, t.ownership_epoch AS ownership_epoch,
				1 AS src, i.rowid AS src_rowid, i.created_at AS created_at
			FROM eligible_threads t
			CROSS JOIN thread_fork_lineage l ON l.thread_id = t.id
			CROSS JOIN thread_import_chunks refs ON refs.thread_id = l.ancestor_id
			CROSS JOIN import_history_items i ON i.chunk_id = refs.chunk_id
			WHERE (i.turn_index, i.item_index) < (l.cut_turn_index, l.cut_item_index)
				AND LOWER(i.summary) LIKE ` + pat + ` ESCAPE '\'
				AND NOT EXISTS (
					SELECT 1 FROM thread_import_item_overrides o
					WHERE o.thread_id = refs.thread_id AND o.item_id = i.id
				)
				AND NOT EXISTS (
					SELECT 1 FROM thread_fork_hidden hidden
					WHERE hidden.thread_id = l.thread_id AND hidden.item_id = i.id
				)
				AND NOT EXISTS (
					SELECT 1 FROM thread_fork_lineage nearer
					JOIN thread_fork_hidden hidden ON hidden.thread_id = nearer.ancestor_id AND hidden.item_id = i.id
					WHERE nearer.thread_id = l.thread_id AND nearer.depth < l.depth
				)
		)
		ORDER BY created_at DESC
		` + limitSuffix(limit)
}

type globalItemCandidate struct {
	threadID       string
	threadTitle    string
	provider       string
	ownershipEpoch int64
	src            int
	rowID          int64
}

type globalItemFields struct {
	id        string
	turnIndex int
	itemIndex int
	kind      string
	role      string
	summary   string
}

// searchGlobalItemHits returns one hit per item (any thread) whose summary
// matches, newest-first. Item summaries only — title matches come from
// searchTitleHits and are merged in by SearchThreadMessages. paused is as
// searchTitleHits takes it.
//
// Two phases keep multi-100 KB summaries out of SQLite's ORDER BY sorter:
// phase 1 ranks only tiny (thread, source, rowid) candidates up to limit, and
// phase 2 fetches item columns + summary by INTEGER PRIMARY KEY rowid for the
// winning rows only.
func searchGlobalItemHits(q sqlQueryer, pattern, paused string, limit int) ([]ThreadMessageHit, error) {
	rows, err := q.Query(globalItemCandidatesSQL(paused, limit), pattern)
	if err != nil {
		return nil, fmt.Errorf("store: search item summaries: %w", err)
	}
	var (
		candidates   []globalItemCandidate
		localRowIDs  []int64
		importRowIDs []int64
		seenLocal    map[int64]struct{}
		seenImport   map[int64]struct{}
	)
	for rows.Next() {
		var c globalItemCandidate
		if err := rows.Scan(&c.threadID, &c.threadTitle, &c.provider, &c.ownershipEpoch, &c.src, &c.rowID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("store: scan item hit candidate: %w", err)
		}
		candidates = append(candidates, c)
		if c.src == 0 {
			if seenLocal == nil {
				seenLocal = make(map[int64]struct{})
			}
			if _, ok := seenLocal[c.rowID]; !ok {
				seenLocal[c.rowID] = struct{}{}
				localRowIDs = append(localRowIDs, c.rowID)
			}
		} else {
			if seenImport == nil {
				seenImport = make(map[int64]struct{})
			}
			if _, ok := seenImport[c.rowID]; !ok {
				seenImport[c.rowID] = struct{}{}
				importRowIDs = append(importRowIDs, c.rowID)
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("store: search item summaries: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: search item summaries: %w", err)
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	var localByRowID, importByRowID map[int64]globalItemFields
	if len(localRowIDs) > 0 {
		localByRowID, err = hydrateGlobalItemRows(q, hydrateLocalItemsByRowIDSQL, localRowIDs)
		if err != nil {
			return nil, err
		}
	}
	if len(importRowIDs) > 0 {
		importByRowID, err = hydrateGlobalItemRows(q, hydrateImportItemsByRowIDSQL, importRowIDs)
		if err != nil {
			return nil, err
		}
	}

	hits := make([]ThreadMessageHit, 0, len(candidates))
	for _, c := range candidates {
		var f globalItemFields
		var ok bool
		if c.src == 0 {
			f, ok = localByRowID[c.rowID]
		} else {
			f, ok = importByRowID[c.rowID]
		}
		if !ok {
			continue
		}
		hits = append(hits, ThreadMessageHit{
			OwnershipEpoch: c.ownershipEpoch,
			ThreadID:       c.threadID,
			ThreadTitle:    c.threadTitle,
			Provider:       c.provider,
			ItemID:         f.id,
			TurnIndex:      f.turnIndex,
			ItemIndex:      f.itemIndex,
			ItemKind:       f.kind,
			ItemRole:       f.role,
			Summary:        f.summary,
			MatchType:      "item",
		})
	}
	return hits, nil
}

const (
	hydrateLocalItemsByRowIDSQL = `
		SELECT i.rowid, i.id, i.turn_index, i.item_index, i.kind, i.role, i.summary
		FROM json_each(?1) keys
		CROSS JOIN items i ON i.rowid = CAST(keys.value AS INTEGER)`
	hydrateImportItemsByRowIDSQL = `
		SELECT i.rowid, i.id, i.turn_index, i.item_index, i.kind, i.role, i.summary
		FROM json_each(?1) keys
		CROSS JOIN import_history_items i ON i.rowid = CAST(keys.value AS INTEGER)`
)

func hydrateGlobalItemRows(q sqlQueryer, query string, rowIDs []int64) (map[int64]globalItemFields, error) {
	rows, err := q.Query(query, jsonInt64List(rowIDs))
	if err != nil {
		return nil, fmt.Errorf("store: hydrate item hits: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64]globalItemFields, len(rowIDs))
	for rows.Next() {
		var rid int64
		var f globalItemFields
		if err := rows.Scan(&rid, &f.id, &f.turnIndex, &f.itemIndex, &f.kind, &f.role, &f.summary); err != nil {
			return nil, fmt.Errorf("store: scan hydrated item hit: %w", err)
		}
		out[rid] = f
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: hydrate item hits: %w", err)
	}
	return out, nil
}

func jsonInt64List(ids []int64) string {
	var b []byte
	b = append(b, '[')
	for i, id := range ids {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, id, 10)
	}
	b = append(b, ']')
	return string(b)
}

// likePattern folds the query as SQLite LOWER folds the text and wraps it
// in substring wildcards, with the user's own %, _, and \ escaped so they
// are matched literally (paired with the ESCAPE '\' clause in every query
// above).
func likePattern(query string) string {
	// Matching is case-insensitive for ASCII letters and exact for every other character, on both sides.
	return "%" + escapeLike(asciiLower(query)) + "%"
}

// asciiLower lowers ASCII capitals only, as SQLite's built-in LOWER does.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// limitSuffix renders an optional "LIMIT n" clause; non-positive means none.
func limitSuffix(limit int) string {
	if limit > 0 {
		return fmt.Sprintf("LIMIT %d", limit)
	}
	return ""
}

// escapeLike escapes the SQLite LIKE wildcards (%, _) and the escape char
// (\) from the input so an arbitrary user query doesn't behave like a
// pattern. Used in tandem with the ESCAPE '\' clause in the queries.
func escapeLike(in string) string {
	var b strings.Builder
	b.Grow(len(in))
	for _, r := range in {
		switch r {
		case '\\', '%', '_':
			b.WriteRune('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
