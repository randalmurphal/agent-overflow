package threadtools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"agent-overflow/internal/errorsx"
)

// thread_search: one tool for finding threads and for listing them. Rows
// have the same shape either way; a query adds the matched item and a
// snippet.
//
// Each computer searches its own database, so a multi-computer call runs
// on each of them concurrently under SearchTimeout and returns rows
// grouped per computer in that computer's own order. FTS ranks from
// separate indexes are not comparable, so there is no merged ordering to
// offer, and limit applies per computer. A computer that is offline or too
// old contributes an errors row and the rest of the call still succeeds.

type searchArgs struct {
	Query       string   `json:"query"`
	Computers   []string `json:"computers"`
	ThreadID    string   `json:"thread_id"`
	Kind        string   `json:"kind"`
	ProjectID   string   `json:"project_id"`
	Provider    string   `json:"provider"`
	State       string   `json:"state"`
	Archived    *bool    `json:"archived"`
	SpawnedByMe bool     `json:"spawned_by_me"`
	Group       string   `json:"group"`
	Agents      bool     `json:"agents"`
	Since       string   `json:"since"`
	Limit       int      `json:"limit"`
	Cursor      string   `json:"cursor"`
}

type searchRow struct {
	ComputerID   string `json:"computer_id,omitempty"`
	Computer     string `json:"computer,omitempty"`
	ThreadID     string `json:"thread_id"`
	Title        string `json:"title"`
	ProjectID    string `json:"project_id,omitempty"`
	Project      string `json:"project,omitempty"`
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	State        string `json:"state"`
	LastActivity string `json:"last_activity,omitempty"`
	Branch       string `json:"branch,omitempty"`
	Group        string `json:"group,omitempty"`
	Pin          string `json:"pin,omitempty"`
	Archived     bool   `json:"archived"`
	Unread       bool   `json:"unread"`
	// Assistant and SpawnedBy are Thread's.
	Assistant *Assistant `json:"assistant,omitempty"`
	SpawnedBy string     `json:"spawned_by,omitempty"`
	// Self marks the calling thread's own row.
	Self        bool            `json:"self,omitempty"`
	LastMessage *lastMessageRow `json:"last_message,omitempty"`
	ItemID      string          `json:"item_id,omitempty"`
	Snippet     string          `json:"snippet,omitempty"`
}

// lastMessageRow says who spoke last in a row's thread, when, and how the
// message ended: the question "is it waiting on me" in one field.
type lastMessageRow struct {
	Role string `json:"role"`
	At   string `json:"at,omitempty"`
	Text string `json:"text"`
}

func newLastMessageRow(message *LastMessage) *lastMessageRow {
	if message == nil {
		return nil
	}
	text := strings.Join(strings.Fields(message.Tail), " ")
	if message.Clipped {
		text = "…" + text
	}
	return &lastMessageRow{Role: message.Role, At: unixMsToRFC3339(message.At), Text: text}
}

type searchGroup struct {
	ComputerID string      `json:"computer_id,omitempty"`
	Computer   string      `json:"computer,omitempty"`
	Indexing   bool        `json:"indexing,omitempty"`
	More       bool        `json:"more,omitempty"`
	Rows       []searchRow `json:"rows"`
}

// The two result shapes. A computer with no pairings answers with rows
// and nothing about computers at all; a paired one answers with the rows
// grouped per computer. They are separate types so neither can leak the
// other's fields as zero values.
type searchSolo struct {
	Rows     []searchRow `json:"rows"`
	Indexing bool        `json:"indexing,omitempty"`
	More     bool        `json:"more,omitempty"`
	Cursor   string      `json:"cursor,omitempty"`
	Note     string      `json:"note,omitempty"`
}

type searchGrouped struct {
	Computers []searchGroup `json:"computers"`
	Errors    []errorRow    `json:"errors,omitempty"`
	Cursor    string        `json:"cursor,omitempty"`
	Note      string        `json:"note,omitempty"`
}

// searchAnswerShape reads either shape, which is what a peer's reply
// needs: the destination answered in ITS shape, not the caller's.
type searchAnswerShape struct {
	Rows      []searchRow   `json:"rows"`
	Indexing  bool          `json:"indexing"`
	More      bool          `json:"more"`
	Computers []searchGroup `json:"computers"`
	// Errors is the destination's own failure row: it answers about
	// itself only, so a row here means its search did not run and its
	// answer holds no threads.
	Errors []errorRow `json:"errors"`
}

func (c *session) search(ctx context.Context, raw json.RawMessage) (any, error) {
	var args searchArgs
	if err := decode(raw, &args); err != nil {
		return nil, err
	}
	query, err := c.searchQuery(args)
	if err != nil {
		return nil, err
	}
	page, err := decodeCursor(args.Cursor, cursorSearch)
	if err != nil {
		return nil, err
	}
	targets, partial, err := c.searchTargets(ctx, args, &query)
	if err != nil {
		return nil, err
	}
	// The filters settle which rows exist; the cursor is only a row offset
	// into them. Continuing one search's page under another's filters would
	// skip rows without saying so, so the cursor carries what it continues.
	filters := searchFilters(query)
	if args.Cursor != "" && page.Filters != filters {
		return nil, invalidf("cursor already carries the filters of the search it continues. Pass cursor with limit alone, or drop it to start a new search.")
	}

	groups, failures, failure := c.runSearch(ctx, targets, query, page.Offsets)
	return c.searchResult(groups, failures, failure, page.Offsets, filters, partial)
}

// searchFilters fingerprints everything that decides which rows a search
// returns. limit is left out: it sizes a page, it does not change the rows
// a cursor is an offset into.
func searchFilters(query SearchQuery) string {
	archived := ""
	if query.Archived != nil {
		archived = strconv.FormatBool(*query.Archived)
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		query.Query, query.ThreadID, query.Kind, query.ProjectID, query.Provider,
		query.State, archived, strconv.FormatInt(query.SinceUnixMs, 10), query.SpawnedBy, query.Group,
		strconv.FormatBool(query.Agents),
	}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// searchQuery validates the filters and applies the defaults the spec
// names: archived included with a query and excluded without one, and a
// different row count for each.
func (c *session) searchQuery(args searchArgs) (SearchQuery, error) {
	query := SearchQuery{
		Query:     trim(args.Query),
		Kind:      trim(args.Kind),
		ProjectID: trim(args.ProjectID),
		Provider:  trim(args.Provider),
		State:     trim(args.State),
		Group:     trim(args.Group),
		Archived:  args.Archived,
		Agents:    args.Agents,
		Limit:     args.Limit,
	}
	if utf8.RuneCountInString(query.Group) > MaxTitleRunes {
		return SearchQuery{}, invalidf("group must be at most %d characters.", MaxTitleRunes)
	}
	if len(query.Query) > MaxQueryBytes {
		return SearchQuery{}, invalidf("query must be at most %d bytes of search text. Search for a phrase, and narrow the rest with the filters.", MaxQueryBytes)
	}
	if query.Kind != "" && !slices.Contains([]string{"user", "assistant", "tool", "title"}, query.Kind) {
		return SearchQuery{}, invalidf("kind must be one of user, assistant, tool or title.")
	}
	if query.State != "" && !slices.Contains(AllStates, query.State) {
		return SearchQuery{}, invalidf("state must be one of %s.", joinNames(AllStates))
	}
	if args.Since != "" {
		since, err := parseTimestamp(args.Since, "since")
		if err != nil {
			return SearchQuery{}, err
		}
		query.SinceUnixMs = since
	}
	switch {
	case query.Limit == 0 && query.Query != "":
		query.Limit = DefaultSearchLimit
	case query.Limit == 0:
		query.Limit = DefaultListLimit
	case query.Limit < 0 || query.Limit > MaxSearchLimit:
		return SearchQuery{}, invalidf("limit must be between 1 and %d.", MaxSearchLimit)
	}
	if args.SpawnedByMe {
		query.SpawnedBy = c.caller.ThreadID
	}
	if query.Archived == nil && query.Query == "" {
		// A listing is the sidebar's answer, which leaves archived threads
		// out; a query still finds them because the text is the point.
		excluded := false
		query.Archived = &excluded
	}
	return query, nil
}

// searchTargets decides which computers this call covers, and resolves a
// thread_id filter to the one computer that holds it. The second result is
// the computers a fan-out for that filter could not ask, so the answer can
// say it was not complete.
func (c *session) searchTargets(ctx context.Context, args searchArgs, query *SearchQuery) ([]Computer, []Computer, error) {
	if ref := trim(args.ThreadID); ref != "" {
		target, err := c.resolve(ctx, ref, "")
		if err != nil {
			return nil, nil, err
		}
		query.ThreadID = target.ThreadID
		computer, _, _ := c.computerByID(target.ComputerID)
		return []Computer{computer}, target.Partial, nil
	}
	named, err := c.namedComputers(args.Computers)
	if err != nil {
		return nil, nil, err
	}
	return named, nil, nil
}

// namedComputers turns the computers filter into a target list. An empty
// filter covers this computer and every paired one; ["local"] covers this
// one alone. Each entry is an id or a computer name (findComputer).
func (c *session) namedComputers(names []string) ([]Computer, error) {
	if len(names) == 0 {
		return append([]Computer{c.self()}, c.computers...), nil
	}
	targets := make([]Computer, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		computer, _, err := c.findComputer(name)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[computer.ID]; duplicate {
			continue
		}
		seen[computer.ID] = struct{}{}
		targets = append(targets, computer)
	}
	return targets, nil
}

type searchAnswer struct {
	computer Computer
	local    bool
	group    searchGroup
	err      error
	// missing is the refusal of a project_id that names no project of
	// this computer. runSearch decides what it means for the call: an
	// errors row when no computer searched has the project, and an empty
	// group beside one that has it.
	missing error
}

// runSearch answers every target concurrently. The third result is the
// first failure as its own error, which a single-computer call returns
// rather than answering "no threads" for a search that never ran.
func (c *session) runSearch(ctx context.Context, targets []Computer, query SearchQuery, offsets map[string]int) ([]searchGroup, []errorRow, error) {
	answers := concurrently(ctx, SearchTimeout, targets, func(ctx context.Context, computer Computer) searchAnswer {
		_, local, _ := c.computerByID(computer.ID)
		return c.searchOne(ctx, computer, local, query, offsets[offsetKey(computer, local)])
	})

	// A project is one computer's, so a project_id the other computers
	// searched do not have is no failure of theirs, unless no computer has
	// it: then it is a mistyped id or name, refused beside each computer's
	// projects rather than answered with no threads.
	found := slices.ContainsFunc(answers, func(answer searchAnswer) bool { return answer.err == nil && answer.missing == nil })
	groups := make([]searchGroup, 0, len(answers))
	var failures []errorRow
	var failure error
	for _, answer := range answers {
		if answer.missing != nil && found {
			groups = append(groups, c.searchGroup(answer.computer, SearchPage{}))
			continue
		}
		if err := cmp.Or(answer.err, answer.missing); err != nil {
			failures = append(failures, newErrorRow(answer.computer, err))
			if failure == nil {
				failure = err
			}
			continue
		}
		groups = append(groups, answer.group)
	}
	return groups, failures, failure
}

// offsetKey is how a cursor names one computer's page. The local computer
// keys on the empty string so a cursor this computer minted for a peer
// reads as that peer's own local page.
func offsetKey(computer Computer, local bool) string {
	if local {
		return ""
	}
	return computer.ID
}

// searchOne searches one computer. A project named by name or slug is that
// computer's project of that name. A project it does not have, by name or
// by an id no thread there matched, is reported as missing (runSearch).
// The check costs a project listing only on a first page with no rows, and
// a forwarded search leaves it to the computer that asked, which knows
// what the other computers answered.
func (c *session) searchOne(ctx context.Context, computer Computer, local bool, query SearchQuery, offset int) searchAnswer {
	project, err := c.projectArg(ctx, computer, local, query.ProjectID)
	if code, _, _ := errorsx.PublicDetails(err); code == CodeNotFound {
		return searchAnswer{computer: computer, local: local, missing: err}
	}
	if err != nil {
		return searchAnswer{computer: computer, local: local, err: err}
	}
	query.ProjectID = project
	answer := c.searchOn(ctx, computer, local, query, offset)
	if answer.err != nil || project == "" || offset > 0 || len(answer.group.Rows) > 0 || Forwarded(ctx) {
		return answer
	}
	projects, err := c.projectsOn(ctx, computer, local)
	if err != nil {
		answer.err = err
		return answer
	}
	if !slices.ContainsFunc(projects, func(candidate RefCandidate) bool { return candidate.ID == project }) {
		answer.missing = ProjectNotFound(project, projects, c.where(computer, local), nil)
	}
	return answer
}

func (c *session) searchOn(ctx context.Context, computer Computer, local bool, query SearchQuery, offset int) searchAnswer {
	if local {
		query.Offset = offset
		page, err := c.app.SearchThreads(ctx, query)
		if err != nil {
			return searchAnswer{computer: computer, local: true, err: err}
		}
		return searchAnswer{computer: computer, local: true, group: c.searchGroup(computer, page)}
	}
	peer, err := c.app.Peer(ctx, computer.ID)
	if err != nil {
		return searchAnswer{computer: computer, err: err}
	}
	args, err := peerSearchArgs(query, offset)
	if err != nil {
		return searchAnswer{computer: computer, err: err}
	}
	raw, err := peer.Query(ctx, "thread_search", args)
	if err != nil {
		return searchAnswer{computer: computer, err: err}
	}
	var result searchAnswerShape
	if err := peerResult(raw, &result); err != nil {
		return searchAnswer{computer: computer, err: err}
	}
	if len(result.Errors) > 0 && len(result.Computers) == 0 {
		// The destination refused its own search (a query its index
		// rejects, say). An empty group would read as "no threads there".
		row := result.Errors[0]
		code := row.Code
		if code == "" {
			code = CodeUnreachable
		}
		return searchAnswer{computer: computer, err: publicf(code, "%s", row.Error)}
	}
	return searchAnswer{computer: computer, group: c.stampGroup(computer, result)}
}

// peerSearchArgs rebuilds the call for one destination. computers is
// always ["local"] so the destination answers about itself and never fans
// out again, and the page offset rides an ordinary cursor because offsets
// are not a tool parameter.
func peerSearchArgs(query SearchQuery, offset int) (json.RawMessage, error) {
	args := map[string]any{"computers": []string{"local"}, "limit": query.Limit}
	if query.Query != "" {
		args["query"] = query.Query
	}
	if query.ThreadID != "" {
		args["thread_id"] = query.ThreadID
	}
	for key, value := range map[string]string{"kind": query.Kind, "project_id": query.ProjectID, "provider": query.Provider, "state": query.State, "group": query.Group} {
		if value != "" {
			args[key] = value
		}
	}
	if query.Archived != nil {
		args["archived"] = *query.Archived
	}
	if query.SpawnedBy != "" {
		args["spawned_by_me"] = true
	}
	if query.Agents {
		args["agents"] = true
	}
	if query.SinceUnixMs != 0 {
		args["since"] = unixMsToRFC3339(query.SinceUnixMs)
	}
	if offset > 0 {
		// The destination rebuilds this same query from these arguments,
		// so it fingerprints to the same filters and accepts the cursor.
		encoded, err := encodeCursor(cursor{Kind: cursorSearch, Offsets: map[string]int{"": offset}, Filters: searchFilters(query)})
		if err != nil {
			return nil, err
		}
		args["cursor"] = encoded
	}
	return json.Marshal(args)
}

func (c *session) searchGroup(computer Computer, page SearchPage) searchGroup {
	id, name := c.stamp(computer)
	rows := make([]searchRow, 0, len(page.Rows))
	for _, hit := range page.Rows {
		rows = append(rows, c.row(computer, hit))
	}
	return searchGroup{ComputerID: id, Computer: name, Indexing: page.Indexing, More: page.More, Rows: rows}
}

// stampGroup re-stamps a peer's answer. The destination answered in its
// own shape and does not know what this computer calls it, so the rows
// carry no computer fields until they are stamped here.
func (c *session) stampGroup(computer Computer, result searchAnswerShape) searchGroup {
	id, name := c.stamp(computer)
	group := searchGroup{ComputerID: id, Computer: name, Indexing: result.Indexing, More: result.More, Rows: result.Rows}
	if len(result.Computers) > 0 {
		inner := result.Computers[0]
		group.Indexing, group.More, group.Rows = inner.Indexing, inner.More, inner.Rows
	}
	for index := range group.Rows {
		group.Rows[index].ComputerID, group.Rows[index].Computer = id, name
	}
	if group.Rows == nil {
		group.Rows = []searchRow{}
	}
	return group
}

func (c *session) row(computer Computer, hit Hit) searchRow {
	id, name := c.stamp(computer)
	thread := hit.Thread
	return searchRow{
		ComputerID:   id,
		Computer:     name,
		ThreadID:     thread.ID,
		Title:        thread.Title,
		ProjectID:    thread.ProjectID,
		Project:      thread.Project,
		Provider:     thread.Provider,
		Model:        thread.Model,
		State:        State(thread, hit.Live),
		LastActivity: unixMsToRFC3339(thread.LastActivity),
		Branch:       thread.Branch,
		Group:        thread.Group,
		Pin:          thread.Pin,
		Archived:     thread.Archived,
		Unread:       thread.Unread,
		Assistant:    thread.Assistant,
		SpawnedBy:    thread.SpawnedBy,
		Self:         thread.ID == c.caller.ThreadID,
		LastMessage:  newLastMessageRow(hit.LastMessage),
		ItemID:       hit.ItemID,
		Snippet:      hit.Snippet,
	}
}

func (c *session) searchResult(groups []searchGroup, failures []errorRow, failure error, offsets map[string]int, filters string, partial []Computer) (any, error) {
	// Every group's next offset is recorded, not only the ones with more
	// rows: a computer that is done must resume past its rows on the next
	// page rather than from the start, which would repeat them.
	next := make(map[string]int, len(groups))
	more := false
	for _, group := range groups {
		key := group.ComputerID
		if !c.paired() || key == c.caller.ComputerID {
			key = ""
		}
		next[key] = offsets[key] + len(group.Rows)
		if group.More {
			more = true
		}
	}
	encoded := ""
	note := ""
	if more {
		value, err := encodeCursor(cursor{Kind: cursorSearch, Offsets: next, Filters: filters})
		if err != nil {
			return nil, err
		}
		encoded = value
		note = "More rows exist. Pass cursor back unchanged to continue."
	}
	if incomplete := partialNote(partial); incomplete != "" {
		note = appendNote(note, incomplete)
	}
	if !c.paired() {
		// One target, this computer: its failure is the call's failure.
		// Dropping it would answer "no threads" for a query that never ran,
		// and a forwarded call reads this shape on the destination's
		// behalf, so the refusal must be an error there too.
		if failure != nil {
			return nil, failure
		}
		solo := searchSolo{Rows: []searchRow{}, Cursor: encoded, Note: note}
		if len(groups) == 1 {
			solo.Rows, solo.Indexing, solo.More = groups[0].Rows, groups[0].Indexing, groups[0].More
		}
		if solo.Indexing {
			solo.Note = appendNote(solo.Note, "This computer is still building its search index; these results cover what is indexed so far.")
		}
		return solo, nil
	}
	suffixAssistantClashes(groups)
	grouped := searchGrouped{Computers: groups, Errors: failures, Cursor: encoded, Note: note}
	if grouped.Computers == nil {
		grouped.Computers = []searchGroup{}
	}
	for _, group := range groups {
		if group.Indexing {
			grouped.Note = appendNote(grouped.Note, "A computer is still building its search index; its rows cover what is indexed so far.")
			break
		}
	}
	if len(failures) > 0 {
		grouped.Note = appendNote(grouped.Note, "One or more computers did not answer; their threads are not in this result.")
	}
	return grouped, nil
}

// suffixAssistantClashes names an assistant `<name>-<computer>` where an
// assistant on another computer in the same answer has its name, as the
// sidebar does. Names are unique on each computer, so a clash is always
// across computers; the suffix is only in this answer.
func suffixAssistantClashes(groups []searchGroup) {
	type held struct{ name, computerID string }
	var names []held
	for _, group := range groups {
		for _, row := range group.Rows {
			if row.Assistant != nil {
				names = append(names, held{row.Assistant.Name, group.ComputerID})
			}
		}
	}
	// Names compare as the store compares them (store.SameAssistantName):
	// trimmed, under Unicode simple case folding.
	clashes := func(name, computerID string) bool {
		return slices.ContainsFunc(names, func(other held) bool {
			return other.computerID != computerID && strings.EqualFold(strings.TrimSpace(other.name), strings.TrimSpace(name))
		})
	}
	for _, group := range groups {
		for index := range group.Rows {
			row := &group.Rows[index]
			if row.Assistant == nil || !clashes(row.Assistant.Name, group.ComputerID) {
				continue
			}
			named := *row.Assistant
			named.Name += "-" + NameOfComputer(Computer{ID: group.ComputerID, Name: group.Computer})
			row.Assistant = &named
		}
	}
}

func appendNote(note, text string) string {
	if note == "" {
		return text
	}
	return note + " " + text
}

func unixMsToRFC3339(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}
