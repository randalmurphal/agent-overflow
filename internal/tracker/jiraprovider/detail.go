package jiraprovider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"agent-overflow/internal/tracker"
	"agent-overflow/internal/tracker/adf"
	"agent-overflow/internal/tracker/jira"
	"agent-overflow/internal/tracker/trackerapi"
)

// commentPage is the most comments a page holds.
const commentPage = 50

// detailSkipped are the fields Detail shows elsewhere than in Fields,
// besides the card's (cardFieldIDs): the description, and the comments,
// attachments, links, subtasks and worklogs it lists itself.
var detailSkipped = []string{"description", "comment", "attachment", "issuelinks", "subtasks", "worklog"}

// Detail reads one issue whole: every field with the edit screen's
// metadata, its links and attachments, the whole changelog and the moves
// its workflow allows now in one read (jira.IssueDetail, which reads the
// older changelog when Jira embeds only its newest entries), and the
// newest page of comments in another, while the field catalog is read;
// the first to fail ends the others and is the error. Nothing the detail
// holds is older than the card's update time
// (tracker.Capabilities.DetailMovesUpdated): the comments are asked for
// beside the issue, and asked for again once the issue's read has
// returned when the first answer may be older than that time
// (readIssue).
func (p *Provider) Detail(ctx context.Context, issue tracker.IssueID) (tracker.Detail, error) {
	if err := checkIssue(issue); err != nil {
		return tracker.Detail{}, err
	}
	var (
		s    site
		read issueRead
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		s, err = p.site(gctx)
		return err
	})
	g.Go(func() (err error) {
		read, err = p.readIssue(gctx, issue)
		return err
	})
	if err := g.Wait(); err != nil {
		return tracker.Detail{}, err
	}
	s, err := p.siteNaming(ctx, s, read)
	if err != nil {
		return tracker.Detail{}, err
	}
	return p.detailOf(s, issue, read)
}

// siteNaming is s, or the catalog read again when s lacks a field reads
// show (detailFieldIDs): a field added since the catalog was read shows
// with its name and kind.
func (p *Provider) siteNaming(ctx context.Context, s site, reads ...issueRead) (site, error) {
	var named []string
	for _, r := range reads {
		if r.full.Issue != nil {
			named = append(named, detailFieldIDs(r.full.Issue, r.full.Edit)...)
		}
	}
	for _, id := range named {
		if _, ok := s.field(id); !ok {
			return p.site(ctx, named...)
		}
	}
	return s, nil
}

// issueRead is what the requests on one issue's own paths returned: the
// issue, its newest comments and its remote links.
type issueRead struct {
	full     jira.IssueDetail
	comments tracker.CommentPage
	links    []jira.RemoteLink
}

// currentRead is a detail's tracker.IssueRead: what the first write
// after the read takes as current (Move, Edit), the issue, its edit
// screen and its moves. A write session keeps it through an approval
// wait, so it holds nothing else of the read: no changelog.
type currentRead struct {
	issue tracker.IssueID
	full  jira.IssueDetail
}

func (r *currentRead) ReadIssue() tracker.IssueID { return r.issue }

// currentOf is in's read when it is one of this provider's of issue, else
// nil.
func currentOf(read tracker.IssueRead, issue tracker.IssueID) *jira.IssueDetail {
	if r, ok := read.(*currentRead); ok && r.issue == issue {
		return &r.full
	}
	return nil
}

// commentsMargin is how far past the issue's update Jira's clock on a
// comments answer must be for comments asked for beside the issue to be
// taken as no older than the update. It covers a change that commits
// after the time it stamps on the issue and the difference between the
// clocks of the Jira nodes that answer the two requests. Unverified:
// that the two together stay within it.
const commentsMargin = 5 * time.Second

// readIssue makes the requests on issue's own paths: the issue, and its
// newest comments beside it. Each names the issue, so a not found from it
// is the issue's: gone, or not visible to the user. A failure of the
// issue's read is the error whatever the comments answered, and ends
// their read.
//
// Comments asked for beside the issue may have been read before a change
// the issue's answer holds. Jira's clock on the comments answer (its Date,
// the second the answer began), less how long the request took, is no
// later than when Jira read them. When that is commentsMargin or more
// past the issue's update, the comments are no older than the update and
// stand. Otherwise (an issue changed in the last seconds, or an answer
// with no Date) they are read again, after the issue's read as a read in
// turn would. The issue's web links are asked for beside it too.
func (p *Provider) readIssue(ctx context.Context, issue tracker.IssueID) (read issueRead, err error) {
	var (
		beside    jira.CommentPage
		besideErr error
		took      time.Duration
		linksErr  error
	)
	bctx, end := context.WithCancel(ctx)
	defer end()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		start := time.Now()
		beside, besideErr = p.latestComments(bctx, issue)
		took = time.Since(start)
	}()
	linked := make(chan struct{})
	go func() {
		defer close(linked)
		read.links, linksErr = p.webLinks(bctx, issue)
	}()
	full, err := p.jira.IssueDetail(ctx, string(issue))
	if err != nil {
		end()
	}
	<-answered
	<-linked
	switch {
	case err != nil:
		return issueRead{}, fmt.Errorf("jiraprovider: detail of %s: %w", issue, err)
	case besideErr != nil:
		return issueRead{}, besideErr
	case linksErr != nil:
		return issueRead{}, linksErr
	}
	read.full = full
	if !commentsCover(beside.Date, took, read.full.Issue.Updated) {
		if beside, err = p.latestComments(ctx, issue); err != nil {
			return issueRead{}, err
		}
	}
	read.comments = commentsOf(beside)
	return read, nil
}

// commentsCover reports whether comments Jira answered at date, to a
// request that took took, were read commentsMargin or more after updated.
func commentsCover(date time.Time, took time.Duration, updated time.Time) bool {
	return !date.IsZero() && !date.Add(-took-commentsMargin).Before(updated)
}

// webLinks reads issue's remote links, which no field of the issue holds.
// An answer that refuses the links alone (403, or 404 of an issue whose
// own read answers) is none: a site may keep them from an account that
// reads the issue.
func (p *Provider) webLinks(ctx context.Context, issue tracker.IssueID) ([]jira.RemoteLink, error) {
	got, err := p.jira.RemoteLinks(ctx, string(issue))
	if se, ok := errors.AsType[*trackerapi.StatusError](err); ok && (se.Status == http.StatusForbidden || se.Status == http.StatusNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("jiraprovider: web links of %s: %w", issue, err)
	}
	return got, nil
}

// latestComments reads issue's newest page of comments.
func (p *Provider) latestComments(ctx context.Context, issue tracker.IssueID) (jira.CommentPage, error) {
	got, err := p.jira.LatestComments(ctx, string(issue), commentPage)
	if err != nil {
		return jira.CommentPage{}, fmt.Errorf("jiraprovider: comments of %s: %w", issue, err)
	}
	return got, nil
}

// detailOf is issue's detail from its read and the site's field catalog.
func (p *Provider) detailOf(s site, issue tracker.IssueID, read issueRead) (tracker.Detail, error) {
	full, comments := read.full, read.comments
	is := full.Issue
	cat := newCatalog()
	var d tracker.Detail
	var err error
	if d.Card, err = s.cardOf(is, cat); err != nil {
		return tracker.Detail{}, err
	}
	for _, pr := range is.Problems {
		if pr.Field == "description" {
			return tracker.Detail{}, fmt.Errorf("jiraprovider: detail of %s: description: %w", issue, pr.Err)
		}
	}
	d.Description = adf.ToMarkdown(is.Description)
	cat.user(is.Reporter)
	d.Fields = detailFields(s, is, full.Edit, cat)
	for _, l := range is.Links {
		d.Links = append(d.Links, linkOf(l, cat))
	}
	for _, st := range is.Subtasks {
		d.Children = append(d.Children, refOf(st, cat))
	}
	for _, l := range read.links {
		if l.URL != "" {
			d.WebLinks = append(d.WebLinks, tracker.WebLink{ID: l.ID, Title: l.Title, URL: l.URL})
		}
	}
	for _, a := range is.Attachments {
		d.Attachments = append(d.Attachments, attachmentOf(a, cat))
	}
	d.Comments = comments
	cat.merge(d.Comments.Catalog)
	d.History = events(full.Changelog, s, cat)
	d.StatusChanged = latestStatusChange(full.Changelog)
	if !full.Date.IsZero() {
		d.HistoryTo = full.Date.Add(-historySettle)
	}
	d.Moves = movesOf(full.Transitions, cat)
	d.Estimates = estimatesOf(s, is)
	d.Catalog = cat.out
	d.Read = &currentRead{issue: issue, full: jira.IssueDetail{Issue: full.Issue, Edit: full.Edit, Transitions: full.Transitions}}
	return d, nil
}

// detailsAtOnce is how many issues Details reads at a time.
const detailsAtOnce = 4

// Details reads each issue as Detail does, detailsAtOnce at a time, with
// one read of the field catalog for all: Jira reads one issue's detail a
// request, so N issues cost N times an issue's requests. An issue whose
// own requests Jira answers 404 is Missing; any other failure, a 404 of
// the field catalog included, ends the reads in flight and is the error.
func (p *Provider) Details(ctx context.Context, issues []tracker.IssueID) (tracker.Details, error) {
	for i, issue := range issues {
		if err := checkIssue(issue); err != nil {
			return tracker.Details{}, err
		}
		if slices.Contains(issues[:i], issue) {
			return tracker.Details{}, invalidf("issue %s is named twice", issue)
		}
	}
	var s site
	reads := make([]issueRead, len(issues))
	missing := make([]bool, len(issues))
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		s, err = p.site(gctx)
		return err
	})
	g.Go(func() error {
		each, ectx := errgroup.WithContext(gctx)
		each.SetLimit(detailsAtOnce)
		for i, issue := range issues {
			each.Go(func() (err error) {
				reads[i], err = p.readIssue(ectx, issue)
				if errors.Is(err, trackerapi.ErrNotFound) {
					missing[i], err = true, nil
				}
				return err
			})
		}
		return each.Wait()
	})
	if err := g.Wait(); err != nil {
		return tracker.Details{}, err
	}
	s, err := p.siteNaming(ctx, s, reads...)
	if err != nil {
		return tracker.Details{}, err
	}
	var out tracker.Details
	for i, issue := range issues {
		if missing[i] {
			out.Missing = append(out.Missing, issue)
			continue
		}
		d, err := p.detailOf(s, issue, reads[i])
		if err != nil {
			return tracker.Details{}, err
		}
		out.Details = append(out.Details, d)
	}
	return out, nil
}

// estimatesOf are is's values of every number field the read returned,
// null included, as a board estimating by the field reads them
// (jira.Issue.Estimate): measured, a number field in the issue's context
// comes as null when unset, and one outside it is left out, so the
// issue's boards that estimate by it keep their own read's value
// (tracker.Detail.EstimateBy). A value that is not a number is left out
// too; the field shows read-only (detailFields), and the board's read of
// it fails.
func estimatesOf(s site, is *jira.Issue) []tracker.FieldEstimate {
	var out []tracker.FieldEstimate
	for id := range is.Raw {
		if f, ok := s.field(id); !ok || f.Schema.Type != "number" {
			continue
		}
		v, set, err := is.Estimate(id)
		if err != nil {
			continue
		}
		fe := tracker.FieldEstimate{Field: id}
		if set {
			fe.Value = &v
		}
		out = append(out, fe)
	}
	slices.SortFunc(out, func(a, b tracker.FieldEstimate) int { return cmp.Compare(a.Field, b.Field) })
	return out
}

// detailFields are is's fields a detail lists (listed): every field with
// a value a person can read, and every field the edit screen offers. A
// value that does not have its kind's shape is shown read-only.
func detailFields(s site, is *jira.Issue, screen jira.Screen, cat *catalog) []tracker.Field {
	ids := map[string]bool{}
	for _, id := range detailFieldIDs(is, screen) {
		ids[id] = true
	}
	for _, id := range []string{"reporter", "components", "fixVersions", "resolution", "duedate"} {
		if v, ok := valueOf(is, id, tracker.KindReadOnly, false, cat); ok && !v.Empty() {
			ids[id] = true
		}
	}
	var out []tracker.Field
	for id := range ids {
		meta, onScreen := screenField(screen, id)
		cf, inCatalog := s.field(id)
		schema, name := cf.Schema, cf.Name
		if !inCatalog {
			schema, name = meta.Schema, cmp.Or(meta.Name, id)
		}
		if !s.listed(id, schema) {
			continue
		}
		kind, list := kindOf(schema)
		f := tracker.Field{ID: neutralField(id), Name: name, Kind: kind, List: list}
		if onScreen {
			f.Required, f.Editable = meta.Required, settable(meta, kind)
		}
		v, ok := valueOf(is, id, kind, list, cat)
		if !ok {
			f.Kind, f.List, f.Editable = tracker.KindReadOnly, false, false
			v = readOnly(is.Raw[id])
		}
		if v.Empty() && !onScreen {
			continue
		}
		f.Value = v
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b tracker.Field) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	return out
}

// listed reports whether a detail lists the field id of schema: every
// field but the card's (cardFieldIDs), those detailSkipped names, the
// sprint and rank fields, the two that repeat the card (the status's
// category, and the epic link, which the parent holds), and the progress
// counts, whose value has no text. Detail and Fields both list by it, so
// a field a project pins from Settings is one its tickets can show.
func (s site) listed(id string, schema jira.Schema) bool {
	switch {
	case slices.Contains(cardFieldIDs, id), slices.Contains(detailSkipped, id), id == s.sprint:
		return false
	case schema.Custom == rankType, schema.Custom == epicLinkType, schema.System == "statusCategory", schema.Type == "progress":
		return false
	}
	return true
}

// Fields are the site's fields a detail lists (listed), from the field
// catalog the client caches, each once, by name and then ID.
func (p *Provider) Fields(ctx context.Context) ([]tracker.Field, error) {
	s, err := p.site(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []tracker.Field
	for f := range s.fields.All() {
		if seen[f.ID] || !s.listed(f.ID, f.Schema) {
			continue
		}
		seen[f.ID] = true
		kind, list := kindOf(f.Schema)
		out = append(out, tracker.Field{ID: neutralField(f.ID), Name: cmp.Or(f.Name, f.ID), Kind: kind, List: list})
	}
	slices.SortFunc(out, func(a, b tracker.Field) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	return out, nil
}

// detailFieldIDs are the fields of is that hold a value and those screen
// offers, which a detail names through the catalog.
func detailFieldIDs(is *jira.Issue, screen jira.Screen) []string {
	var ids []string
	for id, raw := range is.Raw {
		if !jira.FieldValue(raw).Null() {
			ids = append(ids, id)
		}
	}
	for _, f := range screen.Fields {
		ids = append(ids, f.ID)
	}
	return ids
}

// screenField is the field with exactly id on screen.
func screenField(screen jira.Screen, id string) (jira.FieldMeta, bool) {
	i := slices.IndexFunc(screen.Fields, func(f jira.FieldMeta) bool { return f.ID == id })
	if i < 0 {
		return jira.FieldMeta{}, false
	}
	return screen.Fields[i], true
}

func linkOf(l jira.IssueLink, cat *catalog) tracker.Link {
	return tracker.Link{
		ID: tracker.LinkID(l.ID), Type: linkTypeOf(l.Type), Outward: l.Direction == jira.Outward,
		Issue: refOf(l.Issue, cat),
	}
}

// refOf is another issue as an issue names it (a linked issue, a
// subtask), its status added to cat.
func refOf(r jira.IssueRef, cat *catalog) tracker.IssueRef {
	out := tracker.IssueRef{ID: tracker.IssueID(r.ID), Key: r.Key, Title: r.Summary}
	if r.Status != nil {
		out.Status = tracker.StatusID(r.Status.ID)
		cat.status(r.Status)
	}
	return out
}

func attachmentOf(a jira.Attachment, cat *catalog) tracker.Attachment {
	out := tracker.Attachment{ID: tracker.AttachmentID(a.ID), Name: a.Filename, MimeType: a.MimeType, Size: a.Size, Created: a.Created}
	if a.Author != nil {
		out.Author = tracker.UserID(a.Author.AccountID)
		cat.user(a.Author)
	}
	return out
}

// events is a changelog as history events, oldest first, each naming its
// field as a person reads it (eventField). A change of the labels names
// those taken off and those put on (labelsChanged), and one of a length
// of time reads as hours and minutes (secondsFields).
func events(log jira.Changelog, s site, cat *catalog) []tracker.Event {
	var out []tracker.Event
	for _, e := range log.Entries {
		var author tracker.UserID
		if e.Author != nil {
			author = tracker.UserID(e.Author.AccountID)
			cat.user(e.Author)
		}
		for _, it := range e.Items {
			field := eventField(s, it)
			if field == "" {
				continue
			}
			from, to := it.FromText, it.ToText
			switch {
			case it.FieldID == labelsField:
				from, to = labelsChanged(from, to)
			case slices.Contains(secondsFields, it.FieldID):
				from, to = secondsText(from), secondsText(to)
			}
			out = append(out, tracker.Event{At: e.Created, Author: author, Field: field, From: from, To: to})
		}
	}
	return out
}

// changeName is how an event names a change Jira's changelog names by a
// word of its own, and whether it is one. The ID of a worklog says
// nothing a person reads, and the time it logged is a change of its own
// in the same entry: its name is "", no event.
func changeName(word string) (string, bool) {
	switch word {
	case "WorklogId":
		return "", true
	case "WorklogTimeSpent":
		return "logged time", true
	case "IssueParentAssociation":
		return "parent", true
	case "RemoteWorkItemLink":
		return "web link", true
	}
	return "", false
}

// eventField is how an event names the field of it; "" for a change that
// is no event (changeName). Jira's changelog names most fields as its
// own screens do, and some of its own by their ID ("timespent",
// "issuetype"): those read by the catalog's name, in lower case as the
// changelog's other names of Jira's own fields do ("status").
func eventField(s site, it jira.ChangeItem) string {
	if it.FieldID == "" {
		if name, ok := changeName(it.Field); ok {
			return name
		}
		return it.Field
	}
	if it.Field == it.FieldID {
		if f, ok := s.field(it.FieldID); ok && f.Name != "" {
			return strings.ToLower(f.Name)
		}
	}
	return it.Field
}

// labelsField is the ID of Jira's labels field.
const labelsField = "labels"

// labelsChanged is a labels change as an event says it (tracker.Event):
// the labels taken off and those put on, each list in the order Jira
// gave, joined by ", ". Jira's changelog holds the whole set before and
// after, the labels separated by spaces (observed on Jira Cloud, not
// documented by Atlassian; a label holds no space), so a set of ten with
// one added read as twenty labels.
func labelsChanged(from, to string) (removed, added string) {
	before, after := strings.Fields(from), strings.Fields(to)
	only := func(of, not []string) string {
		var out []string
		for _, l := range of {
			if !slices.Contains(not, l) {
				out = append(out, l)
			}
		}
		return strings.Join(out, ", ")
	}
	return only(before, after), only(after, before)
}

// latestStatusChange is the latest change of the status field in log,
// oldest first, with the raw status IDs; zero for none.
func latestStatusChange(log jira.Changelog) tracker.StatusChange {
	var out tracker.StatusChange
	for _, e := range log.Entries {
		for _, it := range e.Items {
			if it.FieldID == "status" {
				out = tracker.StatusChange{Change: tracker.Change{At: e.Created}, From: tracker.StatusID(it.From), To: tracker.StatusID(it.To)}
				if e.Author != nil {
					out.Author = tracker.UserID(e.Author.AccountID)
				}
			}
		}
	}
	return out
}

// Comments is a page of issue's comments, newest first.
func (p *Provider) Comments(ctx context.Context, issue tracker.IssueID, page tracker.PageToken) (tracker.CommentPage, error) {
	if err := checkIssue(issue); err != nil {
		return tracker.CommentPage{}, err
	}
	return p.commentPage(ctx, issue, page)
}

// commentPage reads a page of comments newest first. Jira pages them
// oldest first by offset, so a page token is the offset at which the
// page ends; the first page is the newest comments, read newest first in
// one request (jira.LatestComments). A comment deleted between pages can
// make one repeat; none is skipped.
func (p *Provider) commentPage(ctx context.Context, issue tracker.IssueID, page tracker.PageToken) (tracker.CommentPage, error) {
	var got jira.CommentPage
	var err error
	if page == "" {
		got, err = p.latestComments(ctx, issue)
	} else {
		end, perr := strconv.Atoi(string(page))
		if perr != nil || end <= 0 || strconv.Itoa(end) != string(page) {
			return tracker.CommentPage{}, invalidf("%q is not a comment page of issue %s", page, issue)
		}
		start := max(0, end-commentPage)
		got, err = p.comments(ctx, issue, start, end-start)
	}
	if err != nil {
		return tracker.CommentPage{}, err
	}
	return commentsOf(got), nil
}

// commentsOf is got as the neutral page: newest first, with the token of
// the page before it when there is one.
func commentsOf(got jira.CommentPage) tracker.CommentPage {
	var out tracker.CommentPage
	cat := newCatalog()
	for i := len(got.Comments) - 1; i >= 0; i-- {
		out.Comments = append(out.Comments, commentOf(got.Comments[i], cat))
	}
	if got.StartAt > 0 {
		out.Next = tracker.PageToken(strconv.Itoa(got.StartAt))
	}
	out.Catalog = cat.out
	return out
}

// comments reads n comments from start. A page that starts elsewhere, or
// holds fewer than asked while more follow it, fails the read: paging
// from it would skip the comments between it and the next page.
func (p *Provider) comments(ctx context.Context, issue tracker.IssueID, start, n int) (jira.CommentPage, error) {
	got, err := p.jira.Comments(ctx, string(issue), start, n)
	switch {
	case err != nil:
		return jira.CommentPage{}, fmt.Errorf("jiraprovider: comments of %s: %w", issue, err)
	case got.StartAt != start || len(got.Comments) < n && start+len(got.Comments) < got.Total:
		return jira.CommentPage{}, fmt.Errorf("jiraprovider: comments of %s: asked for %d from %d, Jira sent %d from %d of %d",
			issue, n, start, len(got.Comments), got.StartAt, got.Total)
	}
	return got, nil
}

func commentOf(c jira.Comment, cat *catalog) tracker.Comment {
	out := tracker.Comment{ID: tracker.CommentID(c.ID), Body: adf.ToMarkdown(c.Body), Created: c.Created, Updated: c.Updated, Internal: c.Internal}
	if c.Author != nil {
		out.Author = tracker.UserID(c.Author.AccountID)
		cat.user(c.Author)
	}
	return out
}

// Moves are the transitions the user can make on issue now, with the
// fields their screens take.
func (p *Provider) Moves(ctx context.Context, issue tracker.IssueID) ([]tracker.Move, error) {
	if err := checkIssue(issue); err != nil {
		return nil, err
	}
	return p.moves(ctx, issue, newCatalog())
}

func (p *Provider) moves(ctx context.Context, issue tracker.IssueID, cat *catalog) ([]tracker.Move, error) {
	ts, err := p.jira.Transitions(ctx, string(issue))
	if err != nil {
		return nil, fmt.Errorf("jiraprovider: moves of %s: %w", issue, err)
	}
	return movesOf(ts, cat), nil
}

// movesOf are the transitions of ts the user can make now.
func movesOf(ts []jira.Transition, cat *catalog) []tracker.Move {
	var out []tracker.Move
	for _, t := range ts {
		if !t.Available {
			continue
		}
		m := tracker.Move{ID: tracker.MoveID(t.ID), Name: t.Name, To: tracker.StatusID(t.To.ID)}
		cat.status(&t.To)
		for _, f := range t.Fields.Fields {
			m.Fields = append(m.Fields, offeredField(f))
		}
		out = append(out, m)
	}
	return out
}
