package jiraprovider

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/tracker"
	"agent-overflow/internal/tracker/jira/jiratest"
)

// boardIndex is a fake of board 3's issue list as the delta queries it.
// It reads the two JQL shapes the delta sends with the measured meaning
// of their time literal, milliseconds since the epoch, and of `id`, the
// issue key (docs/references/tracker-api-measurements.md): the order is
// by update time, then project key, then key number; `id > N` is the
// issues of N's project with a greater key number, and a 400 when no
// issue has ID N. It also reads the ID list a write's board check sends.
// It answers the matching issues two to a page, with a page token while
// more match. Its answers carry date as their Date header, and none when
// date is zero.
type boardIndex struct {
	t       *testing.T
	mu      sync.Mutex
	issues  []indexed
	warn    string
	reverse bool // answer each page in the wrong order
	token   bool // name a next page whatever matched
	date    time.Time
	jql     []string
}

// at sets the Date the index answers with.
func (x *boardIndex) at(date time.Time) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.date = date
}

type indexed struct {
	id      int64
	project string
	num     int64
	updated time.Time
}

var (
	startJQL  = regexp.MustCompile(`^updated >= (\d+) ORDER BY updated ASC, id ASC$`)
	resumeJQL = regexp.MustCompile(`^\(updated > (\d+) OR \(updated >= (\d+) AND \(id > (\d+) OR project not in \(("[A-Z]+"(?:, "[A-Z]+")*)\)\)\)\) ORDER BY updated ASC, id ASC$`)
	idsJQL    = regexp.MustCompile(`^id in \((\d+(?:, \d+)*)\)$`)
)

// set puts issue id on the board as WEB's, its key number the ID's
// distance from 10000, updated at updated.
func (x *boardIndex) set(id int64, updated time.Time) {
	x.setKey(id, "WEB", id-10000, updated)
}

// setKey puts issue id on the board with the key project-num.
func (x *boardIndex) setKey(id int64, project string, num int64, updated time.Time) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.issues = slices.DeleteFunc(x.issues, func(i indexed) bool { return i.id == id })
	x.issues = append(x.issues, indexed{id, project, num, updated})
	slices.SortFunc(x.issues, func(a, b indexed) int {
		return cmp.Or(cmp.Compare(a.updated.UnixMilli(), b.updated.UnixMilli()), cmp.Compare(a.project, b.project), cmp.Compare(a.num, b.num))
	})
}

// drop takes issue id off the site.
func (x *boardIndex) drop(id int64) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.issues = slices.DeleteFunc(x.issues, func(i indexed) bool { return i.id == id })
}

// errRefused is a query the delta sends that Jira refuses with a 400.
var errRefused = errors.New("refused")

// match is the predicate jql states. It fails with errRefused for a
// query that names an issue the site lacks, and with another error for a
// query that is not one the delta sends.
func (x *boardIndex) match(jql string) (func(indexed) bool, error) {
	num := func(s string) int64 {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			x.t.Error(err)
		}
		return n
	}
	if m := startJQL.FindStringSubmatch(jql); m != nil {
		ms := num(m[1])
		return func(is indexed) bool { return is.updated.UnixMilli() >= ms }, nil
	}
	if m := idsJQL.FindStringSubmatch(jql); m != nil {
		var listed []int64
		for s := range strings.SplitSeq(m[1], ", ") {
			listed = append(listed, num(s))
		}
		return func(is indexed) bool { return slices.Contains(listed, is.id) }, nil
	}
	if m := resumeJQL.FindStringSubmatch(jql); m != nil && m[1] == m[2] {
		ms, id := num(m[1]), num(m[3])
		i := slices.IndexFunc(x.issues, func(is indexed) bool { return is.id == id })
		if i < 0 {
			return nil, errRefused
		}
		named := x.issues[i]
		var seen []string
		for s := range strings.SplitSeq(m[4], ", ") {
			seen = append(seen, strings.Trim(s, `"`))
		}
		return func(is indexed) bool {
			at := is.updated.UnixMilli()
			return at > ms || at >= ms && (is.project == named.project && is.num > named.num || !slices.Contains(seen, is.project))
		}, nil
	}
	return nil, errors.New("not a delta query")
}

func (x *boardIndex) serve(w http.ResponseWriter, r *http.Request, b []byte) {
	x.mu.Lock()
	defer x.mu.Unlock()
	q := r.URL.Query()
	keep, err := x.match(q.Get("jql"))
	x.jql = append(x.jql, q.Get("jql"))
	if errors.Is(err, errRefused) && q.Get("nextPageToken") == "" {
		jiratest.Reply(400, `{"errorMessages":["Issue does not exist or you do not have permission to see it."],"errors":{}}`)(w, r, b)
		return
	}
	if err != nil || q.Get("nextPageToken") != "" {
		x.t.Errorf("delta JQL %q token %q", q.Get("jql"), q.Get("nextPageToken"))
		jiratest.Reply(400, `{}`)(w, r, b)
		return
	}
	var match []indexed
	for _, is := range x.issues {
		if keep(is) {
			match = append(match, is)
		}
	}
	end := min(2, len(match))
	var out []map[string]any
	for _, is := range match[:end] {
		out = append(out, issue(decimal(is.id), is.project+"-"+decimal(is.num), is.updated.Format("2006-01-02T15:04:05.000-0700"), nil))
	}
	if x.reverse {
		slices.Reverse(out)
	}
	v := map[string]any{"issues": out, "isLast": end == len(match) && !x.token}
	if end < len(match) || x.token {
		v["nextPageToken"] = "next"
	}
	if x.warn != "" {
		v["warningMessages"] = []string{x.warn}
	}
	// A nil Date keeps net/http from adding the wall clock's.
	w.Header()["Date"] = nil
	if !x.date.IsZero() {
		w.Header().Set("Date", x.date.UTC().Format(http.TimeFormat))
	}
	jiratest.Reply(200, mustJSON(v))(w, r, b)
}

func deltaSite(t *testing.T) (*jiratest.Server, *boardIndex) {
	f, _ := newSite(t)
	x := &boardIndex{t: t}
	f.On("GET", board3Issues, x.serve)
	return f, x
}

func ids(page tracker.RowPage) string {
	out := make([]string, len(page.Rows))
	for i, r := range page.Rows {
		out[i] = string(r.Card.ID)
	}
	return strings.Join(out, " ")
}

// walk reads board 3's delta from page on, each page by a Provider made
// afresh as after a restart, until it reports no more, returning the
// pages' rows and the last page.
func walk(t *testing.T, f *jiratest.Server, page tracker.RowPage) ([]string, tracker.RowPage) {
	t.Helper()
	var all []string
	for range 10 {
		var err error
		page, err = newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", From: page.Next})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, ids(page))
		if !page.More {
			return all, page
		}
	}
	t.Fatal("the walk did not end")
	return nil, page
}

// TestChangedRowsResumesWithinOneMillisecond proves a run of issues
// sharing one update millisecond, longer than a page, is delivered once
// each across pages whose cursors were stored between them; that an
// issue a millisecond later with a lower ID follows the run; that the
// JQL sent is exactly the documented shapes; and that only the end of a
// walk steps back to deliver its last minute again: with no Date from
// Jira, every walk that delivered a row ends tracker.DeltaOverlap before
// its newest row.
func TestChangedRowsResumesWithinOneMillisecond(t *testing.T) {
	f, x := deltaSite(t)
	at := time.Date(2026, 11, 10, 15, 0, 30, 250*int(time.Millisecond), time.UTC)
	x.set(10009, at.Add(-2*time.Hour))
	for id := int64(10002); id <= 10006; id++ {
		x.set(id, at)
	}
	x.set(10001, at.Add(time.Millisecond))
	start := at.Add(-time.Hour)

	first, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: start})
	if err != nil || ids(first) != "10002 10003" || !first.More {
		t.Fatalf("page 1: %s more %v %v", ids(first), first.More, err)
	}
	rest, last := walk(t, f, first)
	if got := strings.Join(append([]string{ids(first)}, rest...), " | "); got != "10002 10003 | 10004 10005 | 10006 10001" {
		t.Errorf("the walk delivered %s", got)
	}
	ms := strconv.FormatInt(at.UnixMilli(), 10)
	want := []string{
		"updated >= " + strconv.FormatInt(start.UnixMilli(), 10) + " ORDER BY updated ASC, id ASC",
		"(updated > " + ms + " OR (updated >= " + ms + ` AND (id > 10003 OR project not in ("WEB")))) ORDER BY updated ASC, id ASC`,
		"(updated > " + ms + " OR (updated >= " + ms + ` AND (id > 10005 OR project not in ("WEB")))) ORDER BY updated ASC, id ASC`,
	}
	if !slices.Equal(x.jql, want) {
		t.Errorf("sent\n%s\nwant\n%s", strings.Join(x.jql, "\n"), strings.Join(want, "\n"))
	}
	// The walk ended: the next one starts a minute before the newest row.
	var c cursor
	if err := jsonUnmarshal(last.Next, &c); err != nil || c.AfterMS != at.Add(time.Millisecond-time.Minute).UnixMilli() || c.AfterID != 0 {
		t.Errorf("end cursor %+v %v", c, err)
	}
	page, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", From: last.Next})
	if err != nil || ids(page) != "10002 10003" {
		t.Errorf("the next walk: %s %v", ids(page), err)
	}
}

// TestChangedRowsDeliversUpdatesDuringWalk proves an issue delivered
// early in a walk and updated during it is delivered again after the
// rows before its new time.
func TestChangedRowsDeliversUpdatesDuringWalk(t *testing.T) {
	f, x := deltaSite(t)
	at := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	for id := int64(10001); id <= 10004; id++ {
		x.set(id, at)
	}
	first, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: at})
	if err != nil || ids(first) != "10001 10002" {
		t.Fatalf("page 1: %s %v", ids(first), err)
	}
	x.set(10001, at.Add(time.Second))
	rest, _ := walk(t, f, first)
	if got := strings.Join(rest, " | "); got != "10003 10004 | 10001" {
		t.Errorf("the rest of the walk delivered %s", got)
	}
}

// TestChangedRowsIdleCursorStays proves a cursor at the start of a walk
// that finds nothing keeps its position across several reads and reports
// no more, even when Jira names a next page.
func TestChangedRowsIdleCursorStays(t *testing.T) {
	f, x := deltaSite(t)
	x.token = true
	start := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	want := cursor{V: cursorVersion, Board: "3", AfterMS: start.UnixMilli()}.bytes()
	q := tracker.DeltaQuery{Board: "3", Start: start}
	for i := range 3 {
		page, err := newProvider(t, f, nil).ChangedRows(t.Context(), q)
		if err != nil || len(page.Rows) != 0 || page.More || string(page.Next) != string(want) {
			t.Fatalf("read %d: %+v %v", i, page, err)
		}
		q = tracker.DeltaQuery{Board: "3", From: page.Next}
	}
}

// TestChangedRowsEmptyPageEndsWalk proves a walk whose last page is
// empty, after a page that named a next one, ends like any other walk
// (here with no Date, stepping back by tracker.DeltaOverlap), so a row the index took late, updated just
// before the walk's newest row, is delivered by the next walk.
func TestChangedRowsEmptyPageEndsWalk(t *testing.T) {
	f, x := deltaSite(t)
	x.token = true
	at := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	x.set(10001, at)
	x.set(10002, at)
	first, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: at})
	if err != nil || ids(first) != "10001 10002" || !first.More {
		t.Fatalf("page 1: %s more %v %v", ids(first), first.More, err)
	}
	rest, last := walk(t, f, first)
	if len(rest) != 1 || rest[0] != "" {
		t.Fatalf("the rest of the walk delivered %q", rest)
	}
	var c cursor
	if err := jsonUnmarshal(last.Next, &c); err != nil || c.AfterMS != at.Add(-tracker.DeltaOverlap).UnixMilli() || c.AfterID != 0 {
		t.Fatalf("end cursor %+v %v", c, err)
	}
	x.set(10003, at.Add(-30*time.Second))
	page, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", From: last.Next})
	if err != nil || ids(page) != "10003 10001" {
		t.Errorf("the next walk: %s %v", ids(page), err)
	}
}

// TestChangedRowsStepBackFloor proves a walk's end never steps the cursor
// back before the epoch's first millisecond, which a cursor needs.
func TestChangedRowsStepBackFloor(t *testing.T) {
	f, x := deltaSite(t)
	x.set(10005, time.UnixMilli(1000))
	mid := cursor{V: cursorVersion, Board: "3", AfterMS: 1000, AfterID: 10004, AfterNum: 4, Projects: []string{"WEB"}, InWalk: true}
	x.set(10004, time.UnixMilli(1000))
	page, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", From: mid.bytes()})
	if err != nil || page.More {
		t.Fatalf("got %+v %v", page, err)
	}
	if want := (cursor{V: cursorVersion, Board: "3", AfterMS: 1}).bytes(); string(page.Next) != string(want) {
		t.Errorf("cursor %s, want %s", page.Next, want)
	}
}

// tick reads one delta page from c with a fresh Provider and returns
// its rows, its cursor and the reads it sent.
func tick(t *testing.T, f *jiratest.Server, c tracker.Cursor) (string, tracker.RowPage, int) {
	t.Helper()
	before := f.Count("GET", board3Issues)
	page, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", From: c})
	if err != nil {
		t.Fatal(err)
	}
	return ids(page), page, f.Count("GET", board3Issues) - before
}

// TestChangedRowsIdleBoardDeliversNothing proves that once Jira's clock
// is past the overlap after the newest row, three idle ticks of an
// unchanged board deliver no row at one request each, while without a
// Date each tick delivers the newest minute again.
func TestChangedRowsIdleBoardDeliversNothing(t *testing.T) {
	for _, dated := range []bool{true, false} {
		t.Run(fmt.Sprint("dated=", dated), func(t *testing.T) {
			f, x := deltaSite(t)
			at := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
			x.set(10001, at.Add(-time.Hour))
			x.set(10002, at)
			if dated {
				x.at(at.Add(2 * time.Minute))
			}
			first, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: at.Add(-2 * time.Hour)})
			if err != nil || ids(first) != "10001 10002" || first.More {
				t.Fatalf("the first walk: %s more %v %v", ids(first), first.More, err)
			}
			c := first.Next
			for i := range 3 {
				if dated {
					x.at(at.Add(time.Duration(3+i) * time.Minute))
				}
				got, page, reads := tick(t, f, c)
				want := ""
				if !dated {
					want = "10002"
				}
				if got != want || reads != 1 || page.More {
					t.Errorf("tick %d delivered %q in %d reads, want %q in 1", i+1, got, reads, want)
				}
				c = page.Next
			}
		})
	}
}

// TestChangedRowsLateRowInsideOverlap proves a row Jira's index shows
// only after a walk passed its update time is delivered by the next walk
// when that time is within tracker.DeltaOverlap of the walk's start, and
// that the walk after one whose start is past the overlap resumes
// exactly, delivering nothing again.
func TestChangedRowsLateRowInsideOverlap(t *testing.T) {
	f, x := deltaSite(t)
	at := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	x.set(10001, at)
	x.at(at.Add(30 * time.Second))
	first, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: at.Add(-time.Hour)})
	if err != nil || ids(first) != "10001" {
		t.Fatalf("the first walk: %s %v", ids(first), err)
	}
	// Updated before the row delivered, shown only now.
	x.set(10002, at.Add(-10*time.Second))
	x.at(at.Add(5 * time.Minute))
	got, page, _ := tick(t, f, first.Next)
	if got != "10002 10001" {
		t.Errorf("the next walk delivered %q, want the late row and the overlap again", got)
	}
	if got, _, _ = tick(t, f, page.Next); got != "" {
		t.Errorf("a walk after the overlap delivered %q again", got)
	}
}

// TestChangedRowsExactResumeNamesNoIssue proves a walk that resumes
// exactly starts at the millisecond after its newest row and names no
// issue, so it repeats no row and nothing its cursor holds can stop
// existing between walks: the newest row deleted, the next walk still
// reads.
func TestChangedRowsExactResumeNamesNoIssue(t *testing.T) {
	f, x := deltaSite(t)
	at := time.Date(2026, 11, 10, 15, 0, 0, 250*int(time.Millisecond), time.UTC)
	x.set(10002, at)
	x.at(at.Add(2 * time.Minute))
	first, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: at.Add(-time.Hour)})
	if err != nil || ids(first) != "10002" {
		t.Fatalf("the first walk: %s %v", ids(first), err)
	}
	if want := (cursor{V: cursorVersion, Board: "3", AfterMS: at.UnixMilli() + 1}).bytes(); string(first.Next) != string(want) {
		t.Fatalf("end cursor %s, want %s", first.Next, want)
	}
	x.drop(10002)
	x.set(10003, at.Add(time.Millisecond))
	got, page, _ := tick(t, f, first.Next)
	if got != "10003" {
		t.Errorf("the next walk delivered %q, want only the new row", got)
	}
	if got, _, _ = tick(t, f, page.Next); got != "" {
		t.Errorf("the walk after delivered %q again", got)
	}
}

// TestChangedRowsOrdersOneMillisecondByKey proves a run of one
// millisecond whose numeric IDs do not ascend in key order, as a bulk
// edit leaves issues moved into the project, and that spans several
// projects, is delivered once each in Jira's order across pages: by
// project, then key number. The resume names the last row and the
// projects seen, so the rows of a project the last row's does not
// follow are not lost.
func TestChangedRowsOrdersOneMillisecondByKey(t *testing.T) {
	f, x := deltaSite(t)
	at := time.Date(2026, 11, 10, 15, 0, 30, 250*int(time.Millisecond), time.UTC)
	x.setKey(10009, "APP", 1, at)
	x.setKey(10001, "APP", 2, at)
	x.setKey(10008, "OPS", 7, at)
	x.setKey(10007, "WEB", 1, at)
	x.setKey(10002, "WEB", 2, at)
	x.setKey(10006, "WEB", 3, at)
	x.setKey(10003, "APP", 3, at.Add(time.Millisecond))

	first, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: at})
	if err != nil || ids(first) != "10009 10001" || !first.More {
		t.Fatalf("page 1: %s more %v %v", ids(first), first.More, err)
	}
	rest, _ := walk(t, f, first)
	if got := strings.Join(append([]string{ids(first)}, rest...), " | "); got != "10009 10001 | 10008 10007 | 10002 10006 | 10003" {
		t.Errorf("the walk delivered %s", got)
	}
	ms := strconv.FormatInt(at.UnixMilli(), 10)
	resume := func(after string) string {
		return "(updated > " + ms + " OR (updated >= " + ms + " AND (" + after + "))) ORDER BY updated ASC, id ASC"
	}
	want := []string{
		"updated >= " + ms + " ORDER BY updated ASC, id ASC",
		resume(`id > 10001 OR project not in ("APP")`),
		resume(`id > 10007 OR project not in ("APP", "OPS", "WEB")`),
		resume(`id > 10006 OR project not in ("APP", "OPS", "WEB")`),
	}
	if !slices.Equal(x.jql, want) {
		t.Errorf("sent\n%s\nwant\n%s", strings.Join(x.jql, "\n"), strings.Join(want, "\n"))
	}
}

// TestChangedRowsReadsAgainWhenTheResumeIsRefused proves a walk whose
// last row is deleted between two pages, so that Jira refuses the query
// that names it, reads the row's millisecond again: the rows after the
// deleted one are delivered, the earlier ones of that millisecond once
// more, and the walk goes on from there.
func TestChangedRowsReadsAgainWhenTheResumeIsRefused(t *testing.T) {
	f, x := deltaSite(t)
	at := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	for id := int64(10001); id <= 10005; id++ {
		x.set(id, at)
	}
	first, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: at})
	if err != nil || ids(first) != "10001 10002" || !first.More {
		t.Fatalf("page 1: %s more %v %v", ids(first), first.More, err)
	}
	x.drop(10002)
	rest, _ := walk(t, f, first)
	if got := strings.Join(rest, " | "); got != "10001 10003 | 10004 10005" {
		t.Errorf("the rest of the walk delivered %s", got)
	}
	ms := strconv.FormatInt(at.UnixMilli(), 10)
	if len(x.jql) < 3 || x.jql[2] != "updated >= "+ms+" ORDER BY updated ASC, id ASC" {
		t.Errorf("after the refusal the delta sent %q", x.jql)
	}
}

// TestChangedRowsRefusesDisorder proves a page whose rows are not in
// the order the resume relies on (update time, then project, then key
// number) after the cursor fails the call rather than move the cursor
// where it could skip rows.
func TestChangedRowsRefusesDisorder(t *testing.T) {
	f, x := deltaSite(t)
	at := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	x.set(10001, at)
	x.set(10002, at.Add(time.Millisecond))
	x.reverse = true
	if _, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: at}); err == nil {
		t.Error("a page out of order was taken")
	}
	stamp := func(d time.Duration) string { return at.Add(d).Format("2006-01-02T15:04:05.000-0700") }
	cur := cursor{V: cursorVersion, Board: "3", AfterMS: at.UnixMilli(), AfterID: 10005, AfterNum: 5, Projects: []string{"APP", "WEB"}, InWalk: true, Delivered: true}
	for name, rows := range map[string][]map[string]any{
		"a row before the cursor, which the JQL excludes":          {issue("10003", "WEB-9", stamp(-time.Millisecond), nil)},
		"a row of the cursor's project with no greater key number": {issue("10003", "WEB-5", stamp(0), nil)},
		"a row of a project whose rows were passed":                {issue("10003", "APP-9", stamp(0), nil)},
		"key numbers of one project descending":                    {issue("10003", "WEB-8", stamp(0), nil), issue("10004", "WEB-7", stamp(0), nil)},
		"a project's rows split by another's":                      {issue("10003", "OPS-1", stamp(time.Second), nil), issue("10004", "WEB-9", stamp(time.Second), nil), issue("10006", "OPS-2", stamp(time.Second), nil)},
		"a key that names no project and number":                   {issue("10003", "WEB", stamp(time.Second), nil)},
	} {
		f.On("GET", board3Issues, func(w http.ResponseWriter, r *http.Request, b []byte) {
			jiratest.Reply(200, page("", rows...))(w, r, b)
		})
		if _, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", From: cur.bytes()}); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
	// The order Jira gives: the rest of the project, a project not seen,
	// then later times with any project again.
	f.On("GET", board3Issues, func(w http.ResponseWriter, r *http.Request, b []byte) {
		jiratest.Reply(200, page("", issue("10003", "WEB-8", stamp(0), nil), issue("10004", "ZED-1", stamp(0), nil), issue("10006", "APP-1", stamp(time.Millisecond), nil), issue("10007", "APP-1", stamp(time.Second), nil)))(w, r, b)
	})
	if got, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", From: cur.bytes()}); err != nil || ids(got) != "10003 10004 10006 10007" {
		t.Errorf("a page in Jira's order: %s %v", ids(got), err)
	}
}

// TestChangedRowsRefusesCursors proves a cursor of another board, one
// this package did not write and a query with neither cursor nor start
// are refused before anything is read.
func TestChangedRowsRefusesCursors(t *testing.T) {
	f, _ := deltaSite(t)
	p := newProvider(t, f, nil)
	at := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC).UnixMilli()
	for name, q := range map[string]tracker.DeltaQuery{
		"another board's":             {Board: "3", From: cursor{V: cursorVersion, Board: "4", AfterMS: at}.bytes()},
		"not JSON":                    {Board: "3", From: tracker.Cursor("o2")},
		"an unknown key":              {Board: "3", From: tracker.Cursor(`{"v":2,"board":"3","after_ms":1,"token":"o2"}`)},
		"trailing data":               {Board: "3", From: tracker.Cursor(`{"v":2,"board":"3","after_ms":1} {}`)},
		"the first version":           {Board: "3", From: tracker.Cursor(`{"v":1,"board":"3","after":"2026-11-10T15:00:00Z"}`)},
		"the second version":          {Board: "3", From: tracker.Cursor(`{"v":2,"board":"3","after_ms":1}`)},
		"a later version":             {Board: "3", From: cursor{V: cursorVersion + 1, Board: "3", AfterMS: at}.bytes()},
		"a walk start out of a walk":  {Board: "3", From: cursor{V: cursorVersion, Board: "3", AfterMS: at, StartMS: at}.bytes()},
		"a delivery out of a walk":    {Board: "3", From: cursor{V: cursorVersion, Board: "3", AfterMS: at, Delivered: true}.bytes()},
		"a negative walk start":       {Board: "3", From: cursor{V: cursorVersion, Board: "3", AfterMS: at, InWalk: true, StartMS: -1}.bytes()},
		"no position":                 {Board: "3", From: cursor{V: cursorVersion, Board: "3"}.bytes()},
		"a negative ID":               {Board: "3", From: cursor{V: cursorVersion, Board: "3", AfterMS: at, AfterID: -1}.bytes()},
		"the third version":           {Board: "3", From: tracker.Cursor(`{"v":3,"board":"3","after_ms":1,"after_id":10001}`)},
		"a row with no key number":    {Board: "3", From: cursor{V: cursorVersion, Board: "3", AfterMS: at, AfterID: 10001, Projects: []string{"WEB"}, InWalk: true}.bytes()},
		"a row with no project":       {Board: "3", From: cursor{V: cursorVersion, Board: "3", AfterMS: at, AfterID: 10001, AfterNum: 1, InWalk: true}.bytes()},
		"a row with an empty project": {Board: "3", From: cursor{V: cursorVersion, Board: "3", AfterMS: at, AfterID: 10001, AfterNum: 1, Projects: []string{""}, InWalk: true}.bytes()},
		"projects with no row":        {Board: "3", From: cursor{V: cursorVersion, Board: "3", AfterMS: at, Projects: []string{"WEB"}, InWalk: true}.bytes()},
		"a row outside a walk":        {Board: "3", From: cursor{V: cursorVersion, Board: "3", AfterMS: at, AfterID: 10001, AfterNum: 1, Projects: []string{"WEB"}}.bytes()},
		"no start":                    {Board: "3"},
		"a start in 1970":             {Board: "3", Start: time.Unix(0, 0)},
	} {
		if _, err := p.ChangedRows(t.Context(), q); !errors.Is(err, tracker.ErrInvalidInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := f.Count("GET", board3Issues); n != 0 {
		t.Errorf("%d reads for refused cursors", n)
	}
}

// TestChangedRowsFailsOnWarnings proves a page Jira warned about fails
// the call rather than move the cursor past rows it may lack.
func TestChangedRowsFailsOnWarnings(t *testing.T) {
	f, x := deltaSite(t)
	x.set(10001, time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC))
	x.warn = "The search may be incomplete."
	if _, err := newProvider(t, f, nil).ChangedRows(t.Context(), tracker.DeltaQuery{Board: "3", Start: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)}); err == nil {
		t.Error("a warned page was taken")
	}
}

func jsonUnmarshal(c tracker.Cursor, v *cursor) error {
	got, err := readCursor(tracker.DeltaQuery{Board: "3", From: c})
	if err != nil {
		return fmt.Errorf("cursor %s: %w", c, err)
	}
	*v = got
	return nil
}
