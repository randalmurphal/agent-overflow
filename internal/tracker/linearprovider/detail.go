package linearprovider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/tracker"
	"agent-overflow/internal/tracker/linear"
	"agent-overflow/internal/tracker/trackerapi"
)

// Detail is one issue as its ticket shows it: the issue with its first 50
// comments, every relation each way, its first 50 sub-issues, its team's
// states as moves, its due date and project as fields, and its whole
// history with every ID named.
// Its catalog holds its team's states and the users it shows (assignee,
// comment authors, history actors), each read whole with what names it.
// Linear's attachments are links, not files, so they are its web links
// and it has no attachment. The
// project's name, its labels' names, its team's states and its newest
// 100 history entries, each with the users, cycles, projects, teams,
// parent issues and labels it names, come with the issue in one request,
// and each further page of history with its names in one more; only the
// labels the issue carries beyond its nested list are read by exactly
// their IDs. An entity Linear answers null for, deleted or hidden from the
// key, is shown by its ID.
func (p *Provider) Detail(ctx context.Context, issue tracker.IssueID) (tracker.Detail, error) {
	if issue == "" {
		return tracker.Detail{}, fmt.Errorf("linearprovider: detail: %w: no issue named", tracker.ErrInvalidInput)
	}
	d, err := p.c.Issue(ctx, string(issue))
	if err == nil && d.Trashed {
		// A trashed issue is one the tracker no longer shows, as one it
		// does not return.
		err = fmt.Errorf("%w: the issue is in the trash", trackerapi.ErrNotFound)
	}
	if err != nil {
		return tracker.Detail{}, fmt.Errorf("linearprovider: detail of %s: %w", issue, err)
	}
	out, err := p.details(ctx, []*linear.IssueDetail{d})
	if err != nil {
		return tracker.Detail{}, err
	}
	return out[0], nil
}

// Details reads issues as Detail does, linear.MaxIssueDetails to a
// request (Linear charges a request of several the points of one), then
// what each issue needs beyond its first pages, as Detail does, and the
// labels any of them carries beyond its nested list in one request for
// all of them. An ID Linear does not return, that is no issue ID, or of a
// trashed issue is Missing, as Cards has it: a trashed issue is one the
// tracker no longer shows.
func (p *Provider) Details(ctx context.Context, issues []tracker.IssueID) (tracker.Details, error) {
	for i, issue := range issues {
		if issue == "" || slices.Contains(issues[:i], issue) {
			return tracker.Details{}, fmt.Errorf("linearprovider: details: %w: each issue is named once", tracker.ErrInvalidInput)
		}
	}
	valid, invalid := issueIDs(issues)
	out := tracker.Details{Missing: invalid}
	var read []*linear.IssueDetail
	for chunk := range slices.Chunk(valid, linear.MaxIssueDetails) {
		got, err := p.c.IssueDetails(ctx, chunk)
		if err != nil {
			return tracker.Details{}, fmt.Errorf("linearprovider: details of %d issues: %w", len(chunk), err)
		}
		read = append(read, got...)
	}
	read = slices.DeleteFunc(read, func(d *linear.IssueDetail) bool { return d.Trashed })
	for _, id := range valid {
		if !slices.ContainsFunc(read, func(d *linear.IssueDetail) bool { return d.ID == id }) {
			out.Missing = append(out.Missing, tracker.IssueID(id))
		}
	}
	if len(read) == 0 {
		return out, nil
	}
	var err error
	if out.Details, err = p.details(ctx, read); err != nil {
		return tracker.Details{}, err
	}
	return out, nil
}

// details are ds as their tickets show them: each issue's team's states
// and history past the first page read, then the label names their cards
// need. A card's labels are named as Cards names them (labelNames: the
// issue's own nested list, then the rest by ID), never from the history,
// whose entries name a label as it was then: a detail's card is the card
// a cards read of the same version finds. The history keeps the names its
// entries carry, and takes the card's for a label they do not name.
func (p *Provider) details(ctx context.Context, ds []*linear.IssueDetail) ([]tracker.Detail, error) {
	n := names{states: map[string]string{}, labels: map[string]string{}, users: map[string]string{}, cycles: map[string]string{},
		projects: map[string]string{}, teams: map[string]string{}, issues: map[string]string{}, people: map[string]tracker.User{}}
	states := make([][]linear.WorkflowState, len(ds))
	older := make([][]linear.HistoryEntry, len(ds))
	issues := make([]linear.Issue, len(ds))
	for i, d := range ds {
		issues[i] = d.Issue
		st := d.States
		var err error
		if d.MoreStates {
			if st, err = p.c.WorkflowStates(ctx, d.TeamID); err != nil {
				return nil, fmt.Errorf("linearprovider: workflow states of team %s: %w", d.TeamID, err)
			}
		}
		if states[i], err = boardStates(st); err != nil {
			return nil, err
		}
		n.addIssue(d, states[i])
		if older[i], err = p.olderHistory(ctx, d, n); err != nil {
			return nil, err
		}
	}
	cardLabels, err := p.labelNames(ctx, issues)
	if err != nil {
		return nil, err
	}
	for id, name := range cardLabels {
		if _, ok := n.labels[id]; !ok {
			n.labels[id] = name
		}
	}
	out := make([]tracker.Detail, len(ds))
	for i, d := range ds {
		out[i] = n.detail(d, states[i], older[i], cardLabels)
		out[i].Read = &currentRead{issue: d.DescribedIssue, states: states[i]}
	}
	return out, nil
}

// currentRead is a detail's tracker.IssueRead: the issue with its team
// and description, and its team's states in board order, which the first
// write after the read takes as current (Move, Edit).
type currentRead struct {
	issue  linear.DescribedIssue
	states []linear.WorkflowState
}

func (r *currentRead) ReadIssue() tracker.IssueID { return tracker.IssueID(r.issue.ID) }

// currentOf is read when it is one of this provider's of issue, else nil.
func currentOf(read tracker.IssueRead, issue tracker.IssueID) *currentRead {
	if r, ok := read.(*currentRead); ok && r.ReadIssue() == issue {
		return r
	}
	return nil
}

// detail is d as its ticket shows it, with its team's states and its
// whole history, older being the entries after d's own page, its IDs
// named by n and its card's labels by cardLabels.
func (n names) detail(d *linear.IssueDetail, states []linear.WorkflowState, older []linear.HistoryEntry, cardLabels map[string]string) tracker.Detail {
	out := tracker.Detail{
		Card: card(d.Issue, cardLabels), Description: d.Description,
		Fields:      detailFields(d, n),
		Comments:    commentPage(d.Comments),
		HistoryFrom: d.CreatedAt.Add(creationFold),
		Moves:       moves(states, d.StateID),
	}
	if estimates(d.TeamEstimateScale) {
		// The one estimate an issue has, which its team's board estimates
		// by (Estimate.Field is empty on every Linear board).
		fe := tracker.FieldEstimate{}
		if d.Estimate != nil {
			v := *d.Estimate
			fe.Value = &v
		}
		out.Estimates = []tracker.FieldEstimate{fe}
	}
	for _, r := range d.Relations {
		out.Links = append(out.Links, link(d.ID, r))
	}
	// The sub-issues in the order Linear lists them, its first page (50).
	for _, c := range d.Children {
		out.Children = append(out.Children, tracker.IssueRef{ID: tracker.IssueID(c.ID), Key: c.Identifier, Title: c.Title, Status: tracker.StatusID(c.StateID)})
	}
	out.MoreChildren = d.MoreChildren
	// A Linear attachment is a link to a page, never a file.
	for _, a := range d.Attachments {
		if a.URL != "" {
			out.WebLinks = append(out.WebLinks, tracker.WebLink{ID: a.ID, Title: a.Title, URL: a.URL})
		}
	}
	entry := func(e *linear.HistoryEntry) {
		out.History = append(out.History, n.events(e)...)
		// The latest by time, whatever order the pages list entries in.
		if e.State != nil && (out.StatusChanged.To == "" || e.CreatedAt.After(out.StatusChanged.At)) {
			out.StatusChanged = tracker.StatusChange{Change: tracker.Change{At: e.CreatedAt, Author: tracker.UserID(e.ActorID)},
				From: tracker.StatusID(e.State.From), To: tracker.StatusID(e.State.To)}
		}
	}
	for i := len(older) - 1; i >= 0; i-- {
		entry(&older[i])
	}
	for i := len(d.History.Items) - 1; i >= 0; i-- {
		entry(&d.History.Items[i].HistoryEntry)
	}
	if !d.History.Served.IsZero() {
		out.HistoryTo = d.History.Served.Add(-settleMargin)
	}
	for _, s := range states {
		out.Statuses = append(out.Statuses, status(s))
	}
	out.Users = n.shown(&out)
	return out
}

// shown is the users d shows that n holds whole, each once, in the order
// d first shows them.
func (n names) shown(d *tracker.Detail) []tracker.User {
	var out []tracker.User
	seen := map[tracker.UserID]bool{}
	show := func(id tracker.UserID) {
		if u, ok := n.people[string(id)]; ok && !seen[id] {
			seen[id] = true
			out = append(out, u)
		}
	}
	show(d.Card.Assignee)
	for _, c := range d.Comments.Comments {
		show(c.Author)
	}
	for _, e := range d.History {
		show(e.Author)
	}
	return out
}

// olderHistory is every history entry of d after the page d holds, newest
// first, with what each page names added to n as the page arrives: the
// entities a page came with are not kept past it. History pages in
// Linear's order of creation, which no change moves an entry in.
func (p *Provider) olderHistory(ctx context.Context, d *linear.IssueDetail, n names) ([]linear.HistoryEntry, error) {
	var out []linear.HistoryEntry
	for page := d.History; page.HasNextPage; {
		var err error
		if page, err = p.c.IssueHistory(ctx, d.ID, page.EndCursor); err != nil {
			return nil, fmt.Errorf("linearprovider: history of %s: %w", d.ID, err)
		}
		out = slices.Grow(out, len(page.Items))
		for i := range page.Items {
			n.add(&page.Items[i])
			out = append(out, page.Items[i].HistoryEntry)
		}
	}
	return out, nil
}

func link(issueID string, r linear.Relation) tracker.Link {
	outward := r.Issue.ID == issueID
	other := r.Issue
	if outward {
		other = r.Related
	}
	return tracker.Link{
		ID: tracker.LinkID(r.ID), Type: linkType(r.Type), Outward: outward,
		Issue: tracker.IssueRef{ID: tracker.IssueID(other.ID), Key: other.Identifier, Title: other.Title, Status: tracker.StatusID(other.StateID)},
	}
}

// moves are the team's states other than the issue's own, in board order.
func moves(states []linear.WorkflowState, current string) []tracker.Move {
	var out []tracker.Move
	for _, s := range states {
		if s.ID != current {
			out = append(out, tracker.Move{ID: tracker.MoveID(s.ID), Name: s.Name, To: tracker.StatusID(s.ID)})
		}
	}
	return out
}

// Moves are the issue's team's states other than its own: Linear lets an
// issue move to any of them. The issue and its team's states are one
// read.
func (p *Provider) Moves(ctx context.Context, issue tracker.IssueID) ([]tracker.Move, error) {
	scope, states, err := p.issueStates(ctx, issue)
	if err != nil {
		return nil, err
	}
	return moves(states, scope.StateID), nil
}

// issueStates is an issue's scope with its team's states in board order.
func (p *Provider) issueStates(ctx context.Context, issue tracker.IssueID) (linear.IssueScope, []linear.WorkflowState, error) {
	if issue == "" {
		return linear.IssueScope{}, nil, fmt.Errorf("linearprovider: %w: no issue named", tracker.ErrInvalidInput)
	}
	scope, states, err := p.c.IssueStates(ctx, string(issue))
	if err != nil {
		return linear.IssueScope{}, nil, fmt.Errorf("linearprovider: read issue %s with its team's states: %w", issue, err)
	}
	states, err = boardStates(states)
	return scope, states, err
}

// summary is one issue with its description, without its detail.
func (p *Provider) summary(ctx context.Context, issue tracker.IssueID) (*linear.DescribedIssue, error) {
	if issue == "" {
		return nil, fmt.Errorf("linearprovider: %w: no issue named", tracker.ErrInvalidInput)
	}
	is, err := p.c.IssueSummary(ctx, string(issue))
	if err != nil {
		return nil, fmt.Errorf("linearprovider: read issue %s: %w", issue, err)
	}
	return is, nil
}

// commentPage is p as the neutral model has it, with each author it names
// in its catalog once.
func commentPage(p linear.Page[linear.NamedComment]) tracker.CommentPage {
	out := tracker.CommentPage{}
	seen := map[string]bool{}
	for _, c := range p.Items {
		out.Comments = append(out.Comments, tracker.Comment{
			ID: tracker.CommentID(c.ID), Author: tracker.UserID(c.UserID), Body: c.Body, Created: c.CreatedAt, Updated: c.UpdatedAt,
		})
		if c.User != nil && !seen[c.User.ID] {
			seen[c.User.ID] = true
			out.Users = append(out.Users, user(*c.User))
		}
	}
	if p.HasNextPage {
		out.Next = tracker.PageToken(p.EndCursor)
	}
	return out
}

// Comments is the page of an issue's comments after page, newest first,
// 100 to a page; replies are listed with the rest.
func (p *Provider) Comments(ctx context.Context, issue tracker.IssueID, page tracker.PageToken) (tracker.CommentPage, error) {
	if issue == "" {
		return tracker.CommentPage{}, fmt.Errorf("linearprovider: comments: %w: no issue named", tracker.ErrInvalidInput)
	}
	got, err := p.c.IssueComments(ctx, string(issue), string(page))
	if err != nil {
		return tracker.CommentPage{}, fmt.Errorf("linearprovider: comments of %s: %w", issue, err)
	}
	return commentPage(got), nil
}

// names maps the IDs an issue's detail shows to names. An ID it has no
// name for is shown as itself. people are the users the reads selected
// whole (assignees, comment authors, history actors), for the catalog.
type names struct {
	states, labels, users, cycles, projects, teams, issues map[string]string
	people                                                 map[string]tracker.User
}

// person adds u, when Linear answered one, to the users read whole.
func (n names) person(u *linear.User) {
	if u != nil {
		n.people[u.ID] = user(*u)
	}
}

func (n names) name(of map[string]string, id string) string {
	if id == "" {
		return ""
	}
	if s, ok := of[id]; ok {
		return s
	}
	return id
}

// addIssue names what d and its own page of history name: its labels and
// project from the issue, the states from its team's, and what each entry
// names from what came with it. A label d carries that neither its nested
// list nor an entry names is read by its ID afterwards, in one request
// for every issue.
func (n names) addIssue(d *linear.IssueDetail, states []linear.WorkflowState) {
	for _, l := range d.Labels {
		n.labels[l.ID] = l.Name
	}
	for _, s := range states {
		n.states[s.ID] = s.Name
	}
	if d.ProjectID != "" {
		n.projects[d.ProjectID] = d.ProjectName
	}
	n.person(d.Assignee)
	for _, c := range d.Comments.Items {
		n.person(c.User)
	}
	for i := range d.History.Items {
		n.add(&d.History.Items[i])
	}
}

// add names what e came with. A side Linear answered null for is left
// out, so the event shows its ID.
func (n names) add(e *linear.NamedEntry) {
	n.person(e.Actor)
	for _, u := range []*linear.UserRef{e.FromAssignee, e.ToAssignee} {
		if u != nil {
			n.users[u.ID] = stringsx.FirstNonEmpty(u.Name, u.DisplayName)
		}
	}
	for _, c := range []*linear.CycleRef{e.FromCycle, e.ToCycle} {
		if c != nil {
			n.cycles[c.ID] = cycleName(c.Number, c.Name)
		}
	}
	for _, pr := range []*linear.ProjectRef{e.FromProject, e.ToProject} {
		if pr != nil {
			n.projects[pr.ID] = pr.Name
		}
	}
	for _, t := range []*linear.TeamRef{e.FromTeam, e.ToTeam} {
		if t != nil {
			n.teams[t.ID] = t.Key + " " + t.Name
		}
	}
	for _, is := range []*linear.IssueKey{e.FromParent, e.ToParent} {
		if is != nil {
			n.issues[is.ID] = is.Identifier
		}
	}
	for _, ls := range [][]linear.LabelRef{e.AddedLabels, e.RemovedLabels} {
		for _, l := range ls {
			n.labels[l.ID] = l.Name
		}
	}
}

// events are one history entry as the ticket shows it, a field each.
func (n names) events(e *linear.HistoryEntry) []tracker.Event {
	var out []tracker.Event
	add := func(field, from, to string) {
		out = append(out, tracker.Event{At: e.CreatedAt, Author: tracker.UserID(e.ActorID), Field: field, From: from, To: to})
	}
	change := func(field string, c *linear.Change, of map[string]string) {
		if c != nil {
			add(field, n.name(of, c.From), n.name(of, c.To))
		}
	}
	change("Status", e.State, n.states)
	change("Assignee", e.Assignee, n.users)
	change("Cycle", e.Cycle, n.cycles)
	change("Project", e.Project, n.projects)
	change("Parent", e.Parent, n.issues)
	change("Team", e.Team, n.teams)
	if e.Title != nil {
		add("Title", e.Title.From, e.Title.To)
	}
	if c := e.Estimate; c != nil {
		add("Estimate", number(c.From), number(c.To))
	}
	if c := e.Priority; c != nil {
		add("Priority", priorityName(c.From), priorityName(c.To))
	}
	if len(e.AddedLabelIDs) > 0 || len(e.RemovedLabelIDs) > 0 {
		add("Labels", n.list(n.labels, e.RemovedLabelIDs), n.list(n.labels, e.AddedLabelIDs))
	}
	if e.Archived != nil {
		from, to := "", "archived"
		if !*e.Archived {
			from, to = "archived", ""
		}
		add("Archived", from, to)
	}
	return out
}

func (n names) list(of map[string]string, ids []string) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, n.name(of, id))
	}
	return strings.Join(parts, ", ")
}

func number(v *float64) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(*v)
}

func priorityName(v *float64) string {
	if v == nil {
		return ""
	}
	if i := int(*v); float64(i) == *v && i >= 0 && i < len(priorityNames) {
		return priorityNames[i]
	}
	return number(v)
}
