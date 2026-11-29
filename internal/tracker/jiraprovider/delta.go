package jiraprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"agent-overflow/internal/tracker"
	"agent-overflow/internal/tracker/jira"
)

// The delta pages a board's issues by update time with keyset paging: a
// cursor is the last row delivered, and each page asks Jira for the rows
// after it, ordered by update time then `id` (deltaJQL). JQL takes the
// time as a bare number of milliseconds since the epoch, compared at
// millisecond precision with no time zone involved, and orders by update
// time at that precision. Jira's page tokens are never used, so nothing a
// cursor holds expires, and a result set that shifts between pages skips
// nothing.
//
// Rows of one millisecond are common: a bulk edit stamps every issue it
// changes with one time. Within a millisecond the order and the resume
// follow what `id` means in JQL, which is the issue key and not the
// numeric ID (all measured on the search and on a board list of several
// projects, docs/references/tracker-api-measurements.md):
//   - `ORDER BY id` sorts by project key, then by key number. An issue
//     moved into a project keeps its ID and takes a new key number, so
//     numeric IDs do not ascend in that order.
//   - `id > N` selects the issues of N's project with a greater key
//     number, and no issue of another project.
//   - `id > N` for an N that names no issue, and `project not in` for a
//     project the site lacks, are refused with a 400.
//
// So the rows of the last millisecond that follow the last row delivered
// are the rest of its project (`id > N`) and every project not yet seen
// in that millisecond (`project not in (...)`): the projects seen before
// the last row's are complete, since a millisecond's rows are grouped by
// project. A page is checked against that order, so a Jira that orders
// otherwise fails the read instead of skipping rows.
//
// A walk is the pages from one with no position inside a walk to the
// first that says no more follow. Its first page records walkStart, the
// Date header of Jira's answer to it: Jira's own clock, so this
// computer's has no part. At the end of a walk that delivered a row, on
// its last page or an earlier one, tracker.DeltaResume decides where the
// next walk starts from the newest row delivered and walkStart: at the
// millisecond after that row when every update it could have missed was
// visible to the whole walk, so a board nobody changed delivers nothing;
// otherwise at the time it returns, so the next walk delivers again every
// row updated since. Either way the cursor between walks names a time
// and no issue, so nothing it holds stops naming what it named: only the
// cursor between two pages of one walk names an issue and projects. Jira
// documents that its search may not yet show a recent update: an issue
// whose update the index took only after the walk passed its time is
// read then. A walk that delivered no row keeps its cursor, so an idle
// cursor does not drift back.

const (
	// cursorVersion is the version of the cursor's encoding.
	cursorVersion = 4
	// deltaPage is the most issues one delta page asks for. The board
	// issue list is not clamped the way search is: 500 issues with ten
	// card fields came back in 0.99 s and 1.27 MB against 0.50 s and
	// 214 KB for 100 (docs/references/tracker-api-measurements.md), so a
	// first walk takes a fifth of the requests for about twice the time
	// per page.
	deltaPage = 500
)

// cursor is a delta's position on one board: the rows updated at or after
// AfterMS, in milliseconds since the epoch. Between two pages of a walk it
// also names the last row delivered, which was updated at AfterMS:
// AfterID is its issue ID, AfterNum its key number, and Projects the
// keys of the projects with a row delivered at AfterMS in the order they
// came, its own last. The walk then resumes with the rows after that one
// (deltaJQL). InWalk is set between the pages of a walk: StartMS is then
// walkStart in milliseconds, zero when Jira sent no Date, and Delivered
// reports a row delivered so far.
type cursor struct {
	V         int      `json:"v"`
	Board     string   `json:"board"`
	AfterMS   int64    `json:"after_ms"`
	AfterID   int64    `json:"after_id,omitempty"`
	AfterNum  int64    `json:"after_num,omitempty"`
	Projects  []string `json:"projects,omitempty"`
	InWalk    bool     `json:"in_walk,omitempty"`
	StartMS   int64    `json:"start_ms,omitempty"`
	Delivered bool     `json:"delivered,omitempty"`
}

// readCursor decodes q's cursor, or starts a walk at q.Start's
// millisecond. A cursor that is not one this package wrote for q.Board is
// refused.
func readCursor(q tracker.DeltaQuery) (cursor, error) {
	if q.From == nil {
		if q.Start.IsZero() || q.Start.UnixMilli() <= 0 {
			return cursor{}, invalidf("a delta of board %s needs a cursor or a start after 1970", q.Board)
		}
		return cursor{V: cursorVersion, Board: string(q.Board), AfterMS: q.Start.UnixMilli()}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(q.From))
	dec.DisallowUnknownFields()
	var c cursor
	if err := dec.Decode(&c); err != nil || dec.More() {
		return cursor{}, invalidf("the cursor of board %s is not a Jira delta cursor", q.Board)
	}
	named := c.AfterID > 0
	switch {
	case c.V != cursorVersion:
		return cursor{}, invalidf("the cursor of board %s has version %d, not %d", q.Board, c.V, cursorVersion)
	case c.Board != string(q.Board):
		return cursor{}, invalidf("the cursor is board %q's, not board %s's", c.Board, q.Board)
	case c.AfterMS <= 0 || c.AfterID < 0 || c.AfterNum < 0 || c.StartMS < 0:
		return cursor{}, invalidf("the cursor of board %s names no position", q.Board)
	case named != (c.AfterNum > 0) || named != (len(c.Projects) > 0) || slices.Contains(c.Projects, ""):
		return cursor{}, invalidf("the cursor of board %s names part of a row", q.Board)
	case named && !c.InWalk:
		return cursor{}, invalidf("the cursor of board %s names a row outside a walk", q.Board)
	case !c.InWalk && (c.StartMS != 0 || c.Delivered):
		return cursor{}, invalidf("the cursor of board %s holds a walk it is not in", q.Board)
	}
	return c, nil
}

// from is c starting again at its millisecond: the rows updated at or
// after AfterMS, every row of that millisecond included.
func (c cursor) from(ms int64) cursor {
	c.AfterMS, c.AfterID, c.AfterNum, c.Projects = ms, 0, 0, nil
	return c
}

// end is the cursor the next walk starts from, once the walk c is in
// ends. It names no row: a walk that ends has delivered every row Jira
// showed at or after its position, so the next resumes by time alone.
func (c cursor) end() cursor {
	next := cursor{V: c.V, Board: c.Board, AfterMS: c.AfterMS}
	if !c.Delivered {
		return next
	}
	var walkStart time.Time
	if c.StartMS > 0 {
		walkStart = time.UnixMilli(c.StartMS)
	}
	if restart, exact := tracker.DeltaResume(time.UnixMilli(c.AfterMS), walkStart); exact {
		next.AfterMS = c.AfterMS + 1
	} else {
		next.AfterMS = max(restart.UnixMilli(), 1)
	}
	return next
}

func (c cursor) bytes() tracker.Cursor {
	raw, err := json.Marshal(c)
	if err != nil {
		panic(fmt.Sprintf("jiraprovider: encode a cursor: %v", err))
	}
	return raw
}

// deltaJQL is the JQL of the page after c. With no row named it is
//
//	updated >= <ms> ORDER BY updated ASC, id ASC
//
// and after a row
//
//	(updated > <ms> OR (updated >= <ms> AND (id > <id> OR project not in (<keys>)))) ORDER BY updated ASC, id ASC
//
// which is the rows updated later, and of the same millisecond the rest
// of the row's project and every project not yet seen in it: none of a
// run of same-millisecond rows is skipped or repeated, however many
// pages and projects the run spans. It uses only the operators measured
// at millisecond precision (> and >=) and needs no equality on a time.
func (c cursor) deltaJQL() string {
	ms := strconv.FormatInt(c.AfterMS, 10)
	where := "updated >= " + ms
	if c.AfterID > 0 {
		where = "(updated > " + ms + " OR (updated >= " + ms + " AND (id > " + decimal(c.AfterID) + " OR project not in " + jira.QuoteJQLList(c.Projects...) + ")))"
	}
	return where + " ORDER BY updated ASC, id ASC"
}

// after is c past the row of issue id with key, updated at ms: the
// cursor that names it. It fails when the row does not follow c in the
// order deltaJQL asks for, which is the order the resume relies on.
func (c cursor) after(ms, id int64, key string) (cursor, error) {
	project, num, err := keyParts(key)
	if err != nil {
		return cursor{}, err
	}
	switch {
	case ms < c.AfterMS:
		return cursor{}, fmt.Errorf("updated before the row ahead of it")
	case ms > c.AfterMS || c.AfterID == 0:
		c.Projects = []string{project}
	case project == c.Projects[len(c.Projects)-1]:
		if num <= c.AfterNum {
			return cursor{}, fmt.Errorf("of the same millisecond and project as the row ahead of it, with no greater key number")
		}
	case slices.Contains(c.Projects, project):
		return cursor{}, fmt.Errorf("of the same millisecond as rows of its project that another project's rows follow")
	default:
		c.Projects = append(slices.Clone(c.Projects), project)
	}
	c.AfterMS, c.AfterID, c.AfterNum, c.Delivered = ms, id, num, true
	return c, nil
}

// keyParts is the project key and key number of an issue key.
func keyParts(key string) (project string, num int64, err error) {
	i := strings.LastIndexByte(key, '-')
	if i > 0 {
		num, err = strconv.ParseInt(key[i+1:], 10, 64)
	}
	if i <= 0 || err != nil || num <= 0 {
		return "", 0, fmt.Errorf("with %q for a key, which names no project and number", key)
	}
	return key[:i], num, nil
}

// frontJQL selects the issues of a board's open sprints: what a scrum
// board's screen shows. It names no order, so the board list answers in
// rank order.
const frontJQL = "sprint in openSprints()"

// frontRows is the page a walk of a scrum board with no cursor opens
// with when q asks for one (tracker.DeltaQuery.Front): the rows of the
// board's open sprints, one request, with the cursor the walk starts
// from. A first walk reads a board's issues oldest update first, so the
// sprint a person opens the board to see would arrive in its last pages;
// measured, this page answers in under 1 s
// (docs/references/tracker-api-measurements.md). ok is false when there
// is no such page: Jira refused the query, or no open sprint holds an
// issue. Then the walk starts in the same call.
func (p *Provider) frontRows(ctx context.Context, q tracker.DeltaQuery, b board, s site, start cursor) (_ tracker.RowPage, ok bool, _ error) {
	page, err := p.jira.ListIssues(ctx, jira.ListQuery{
		List: jira.BoardIssues(b.cfg.BoardID), JQL: frontJQL, Fields: b.rowFields(s), MaxResults: deltaPage,
	})
	switch {
	case queryRefused(err):
		return tracker.RowPage{}, false, nil
	case err != nil:
		return tracker.RowPage{}, false, fmt.Errorf("jiraprovider: the open sprints of board %s: %w", q.Board, err)
	case len(page.Issues) == 0:
		return tracker.RowPage{}, false, nil
	}
	cat := newCatalog()
	out := tracker.RowPage{Next: start.bytes(), More: true, Front: true}
	for _, is := range page.Issues {
		row, err := b.rowOf(s, is, cat)
		if err != nil {
			return tracker.RowPage{}, false, err
		}
		out.Rows = append(out.Rows, row)
	}
	out.Catalog = cat.out
	return out, true, nil
}

// ChangedRows is the next page of board's rows updated since q's cursor,
// oldest update first, after the page of a scrum board's open sprints
// when q asks a walk with no cursor for it (frontRows). A page after a
// row whose query Jira refuses (the row's issue or one of its projects is
// gone since the page before) is read again from that row's millisecond,
// which delivers the rows of that millisecond once more and names nothing
// that can be gone.
func (p *Provider) ChangedRows(ctx context.Context, q tracker.DeltaQuery) (tracker.RowPage, error) {
	cur, err := readCursor(q)
	if err != nil {
		return tracker.RowPage{}, err
	}
	b, err := p.board(ctx, q.Board)
	if err != nil {
		return tracker.RowPage{}, err
	}
	s, err := p.site(ctx)
	if err != nil {
		return tracker.RowPage{}, err
	}
	if q.From == nil && q.Front && b.cfg.Type == jira.BoardScrum {
		if page, ok, err := p.frontRows(ctx, q, b, s, cur); err != nil || ok {
			return page, err
		}
	}
	list := func() (jira.SearchPage, error) {
		return p.jira.ListIssues(ctx, jira.ListQuery{
			List: jira.BoardIssues(b.cfg.BoardID), JQL: cur.deltaJQL(), Fields: b.rowFields(s), MaxResults: deltaPage,
		})
	}
	page, err := list()
	if err != nil && cur.AfterID > 0 && queryRefused(err) {
		cur = cur.from(cur.AfterMS)
		page, err = list()
	}
	if err != nil {
		return tracker.RowPage{}, fmt.Errorf("jiraprovider: changes of board %s: %w", q.Board, err)
	}
	if len(page.Warnings) > 0 {
		return tracker.RowPage{}, fmt.Errorf("jiraprovider: changes of board %s: Jira warned %q, so rows may be missing", q.Board, page.Warnings[0].Message)
	}
	cat := newCatalog()
	var out tracker.RowPage
	next := cur
	if !next.InWalk {
		next.InWalk, next.StartMS = true, 0
		if !page.Date.IsZero() {
			next.StartMS = max(page.Date.UnixMilli(), 0)
		}
	}
	for _, is := range page.Issues {
		row, err := b.rowOf(s, is, cat)
		if err != nil {
			return tracker.RowPage{}, err
		}
		id, err := numericID("issue", is.ID)
		if err != nil {
			return tracker.RowPage{}, fmt.Errorf("jiraprovider: changes of board %s: %w", q.Board, err)
		}
		if next, err = next.after(row.Card.Updated.UnixMilli(), id, is.Key); err != nil {
			return tracker.RowPage{}, fmt.Errorf("jiraprovider: changes of board %s: Jira returned issue %s out of order: %w", q.Board, is.Key, err)
		}
		out.Rows = append(out.Rows, row)
	}
	// A page with no rows ends the walk whatever its token says: the next
	// page would ask the same.
	out.More = page.NextPageToken != "" && len(out.Rows) > 0
	if !out.More {
		next = next.end()
	}
	out.Catalog = cat.out
	out.Next = next.bytes()
	return out, nil
}
