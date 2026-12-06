package forgefake

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"agent-overflow/internal/stringsx"
)

// GitLab handlers, served over HTTP at /gitlab/api/v4/. Output shapes
// follow the GitLab REST API; the fields emitted are the ones
// internal/git parses.

var gitlabStates = map[string]string{"open": "opened", "closed": "closed", "merged": "merged"}

func glabNotFound(what string) response {
	return response{
		stdout: []byte(fmt.Sprintf(`{"message":"404 %s Not Found"}`, what)),
		stderr: "404 " + what + " Not Found",
		status: http.StatusNotFound,
		header: http.Header{"Content-Type": {"application/json"}},
	}
}

// glabOK answers a body with the given response headers ("Name: value")
// and a JSON content type unless one of them names another.
func glabOK(body response, headers ...string) response {
	body.header = http.Header{"Content-Type": {"application/json"}}
	for _, header := range headers {
		name, value, _ := strings.Cut(header, ": ")
		body.header.Set(name, value)
	}
	return body
}

// glabProject resolves an escaped project path or numeric id on the
// request's host.
func (e *Engine) glabProject(c *call, escaped string) (*Repo, response, bool) {
	project, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, unhandled("project %q is not path-escaped", escaped), false
	}
	r := e.repoOn("gitlab", c.http.host, project)
	if r == nil {
		return nil, glabNotFound("Project"), false
	}
	return r, response{}, true
}

func (e *Engine) glabMRFrom(c *call, m []string) (*Repo, *Pull, response, bool) {
	r, fail, ok := e.glabProject(c, m[1])
	if !ok {
		return nil, nil, fail, false
	}
	number, _ := strconv.Atoi(m[2])
	p := r.pull(number)
	if p == nil {
		return nil, nil, glabNotFound("Merge Request"), false
	}
	return r, p, response{}, true
}

func gitlabMRURL(r *Repo, p *Pull) string {
	return fmt.Sprintf("https://%s/%s/-/merge_requests/%d", r.Host, r.Project, p.Number)
}

func glabMR(e *Engine, c *call, m []string) response {
	r, p, fail, ok := e.glabMRFrom(c, m)
	if !ok {
		return fail
	}
	return glabOK(jsonResponse(e.gitlabMRJSON(r, p)))
}

// gitlabMRJSON is the single merge request as GitLab answers it, the
// merge fields included. Callers hold mu.
func (e *Engine) gitlabMRJSON(r *Repo, p *Pull) map[string]any {
	var pipeline any
	if p.CI != nil {
		pipeline = gitlabPipelineJSON(r, p.CI)
	}
	source := e.headRepoID(r, p)
	var mergedAt, closedAt, mergeCommit, squashCommit any
	mergedBy, closedBy, mergeUser := "", "", ""
	switch p.State {
	case "merged":
		mergedAt, mergedBy, mergeUser, mergeCommit = p.MergedAt, p.MergedBy, p.MergedBy, p.MergeCommitSHA
		if p.squash {
			squashCommit = p.squashSHA
		}
	case "closed":
		closedAt, closedBy = p.ClosedAt, p.ClosedBy
	}
	armed := p.Readiness.AutoMerge
	if armed != nil {
		mergeUser = armed.By
	}
	out := map[string]any{
		"id":                            r.ID*1000 + int64(p.Number),
		"iid":                           p.Number,
		"project_id":                    r.ID,
		"source_project_id":             source,
		"title":                         p.Title,
		"description":                   p.Body,
		"state":                         gitlabStates[p.State],
		"draft":                         p.Draft,
		"work_in_progress":              p.Draft,
		"source_branch":                 p.HeadRef,
		"target_branch":                 p.BaseRef,
		"sha":                           p.HeadSHA,
		"web_url":                       gitlabMRURL(r, p),
		"author":                        gitlabUser(p.Author, p.AuthorName),
		"changes_count":                 strconv.Itoa(len(diffFiles(p.Diff))),
		"has_conflicts":                 p.Mergeable == "conflicts",
		"detailed_merge_status":         e.gitlabDetailedStatus(r, p),
		"diff_refs":                     gitlabDiffRefs(p),
		"head_pipeline":                 pipeline,
		"user":                          map[string]any{"can_merge": gitlabRoles[r.Merge.Permission] >= gitlabRoles["developer"]},
		"merge_when_pipeline_succeeds":  armed != nil,
		"merge_user":                    gitlabUserOrNulls(mergeUser),
		"merged_at":                     mergedAt,
		"merged_by":                     gitlabUserOrNulls(mergedBy),
		"closed_at":                     closedAt,
		"closed_by":                     gitlabUserOrNulls(closedBy),
		"merge_commit_sha":              mergeCommit,
		"squash_commit_sha":             squashCommit,
		"squash":                        p.squash,
		"force_remove_source_branch":    p.forceRemove,
		"blocking_discussions_resolved": !r.Merge.DiscussionsMustResolve || !gitlabUnresolved(p),
		"merge_after":                   nil,
	}
	maps.Copy(out, e.gitlabManageJSON(r, p))
	return out
}

// gitlabUserOrNulls is a merge request's user field: the user, or an
// object of nulls when there is none, as GitLab answers it.
func gitlabUserOrNulls(username string) map[string]any {
	if username == "" {
		return map[string]any{"id": nil, "username": nil, "name": nil}
	}
	return gitlabUser(username, "")
}

// gitlabUnresolved is whether a resolvable thread is open.
func gitlabUnresolved(p *Pull) bool {
	return slices.ContainsFunc(p.Threads, func(t Thread) bool { return !t.Resolved })
}

// gitlabDetailedStatus is GitLab's detailed_merge_status: the first
// merge check that fails, in GitLab's order (open, checking, draft,
// conflicts, rebase, threads the project requires resolved, the pipeline
// it requires, approvals), else mergeable.
func (e *Engine) gitlabDetailedStatus(r *Repo, p *Pull) string {
	switch {
	case p.State != "open":
		return "not_open"
	case p.Mergeable == "checking":
		return "checking"
	case p.Draft:
		return "draft_status"
	case p.Mergeable == "conflicts":
		return "conflict"
	case p.Readiness.Behind:
		return "need_rebase"
	case r.Merge.DiscussionsMustResolve && gitlabUnresolved(p):
		return "discussions_not_resolved"
	case len(p.ChangeRequests) > 0 && !p.ChangesOverridden:
		return "requested_changes"
	}
	if r.Merge.PipelineMustSucceed {
		switch {
		case p.CI == nil:
			return "ci_must_pass"
		case p.CI.Status == "running" || p.CI.Status == "pending":
			return "ci_still_running"
		case p.CI.Status != "success" && p.CI.Status != "skipped":
			return "ci_must_pass"
		}
	}
	if gitlabApprovalsLeft(p) > 0 {
		return "not_approved"
	}
	return "mergeable"
}

// gitlabApprovalsLeft is the approvals the merge request still needs.
func gitlabApprovalsLeft(p *Pull) int {
	return max(p.Readiness.RequiredApprovals-len(p.Reviews), 0)
}

// gitlabViewerApproved is whether the viewer's approval stands.
func gitlabViewerApproved(p *Pull, viewer string) bool {
	return slices.ContainsFunc(p.Reviews, func(r Review) bool { return strings.EqualFold(r.Author, viewer) })
}

// gitlabCanApprove is user_can_approve: the readiness override, else an
// open merge request the viewer has not approved yet and a role of
// developer or above.
func (e *Engine) gitlabCanApprove(r *Repo, p *Pull) bool {
	if p.State != "open" || gitlabViewerApproved(p, e.viewer) {
		return false
	}
	if can := p.Readiness.ViewerCanApprove; can != nil {
		return *can
	}
	return gitlabRoles[r.Merge.Permission] >= gitlabRoles["developer"]
}

func gitlabDiffRefs(p *Pull) any {
	if p.DiffPending {
		return nil
	}
	return map[string]any{"base_sha": p.BaseSHA, "head_sha": p.HeadSHA, "start_sha": p.StartSHA}
}

func glabApprovals(e *Engine, c *call, m []string) response {
	r, p, fail, ok := e.glabMRFrom(c, m)
	if !ok {
		return fail
	}
	return glabOK(jsonResponse(e.gitlabApprovalsJSON(r, p)))
}

// gitlabApprovalsJSON is the merge request's approval state. With no
// approvals required (GitLab Free) any approval approves it.
func (e *Engine) gitlabApprovalsJSON(r *Repo, p *Pull) map[string]any {
	approved := []map[string]any{}
	for _, review := range p.Reviews {
		approved = append(approved, map[string]any{
			"user":        gitlabUser(review.Author, review.AuthorName),
			"approved_at": review.SubmittedAt,
		})
	}
	left := gitlabApprovalsLeft(p)
	return map[string]any{
		"approvals_required": p.Readiness.RequiredApprovals,
		"approvals_left":     left,
		"approved":           len(approved) > 0 && left == 0,
		"approved_by":        approved,
		"user_has_approved":  gitlabViewerApproved(p, e.viewer),
		"user_can_approve":   e.gitlabCanApprove(r, p),
		// The fake's servers are Enterprise Edition (GET metadata), whose
		// approval state carries it.
		"require_password_to_approve": r.Merge.ApprovalPassword,
	}
}

// glabPage reads per_page and page, refusing any other query parameter
// the route does not list.
func glabPage(rawQuery string, allowed ...string) (url.Values, int, int, error) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, 0, 0, err
	}
	for key := range query {
		if key != "per_page" && key != "page" && !slices.Contains(allowed, key) {
			return nil, 0, 0, fmt.Errorf("query parameter %q is not implemented", key)
		}
	}
	perPage, page := 20, 1
	if raw := query.Get("per_page"); raw != "" {
		if perPage, err = strconv.Atoi(raw); err != nil || perPage <= 0 || perPage > 100 {
			return nil, 0, 0, fmt.Errorf("per_page %q is not 1..100", raw)
		}
	}
	if raw := query.Get("page"); raw != "" {
		if page, err = strconv.Atoi(raw); err != nil || page <= 0 {
			return nil, 0, 0, fmt.Errorf("page %q is not positive", raw)
		}
	}
	return query, perPage, page, nil
}

// paginate slices items for page and answers the X-Next-Page header.
func paginate[T any](items []T, perPage, page int) ([]T, string) {
	start := min((page-1)*perPage, len(items))
	end := min(start+perPage, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(page + 1)
	}
	return items[start:end], next
}

// glabProjectRead answers `GET projects/P`: the project's identity, its
// merge settings and the viewer's access, conditional on its ETag as
// GitLab's is.
func glabProjectRead(e *Engine, c *call, m []string) response {
	r, fail, ok := e.glabProject(c, m[1])
	if !ok {
		return fail
	}
	settings := r.Merge
	var direct any
	if !settings.SharedAccess {
		direct = map[string]any{"access_level": gitlabRoles[settings.Permission], "notification_level": 3}
	}
	var forkedFrom any
	if parent := e.repoOn("gitlab", r.Host, r.Parent); r.Parent != "" && parent != nil {
		forkedFrom = map[string]any{"id": parent.ID, "path_with_namespace": parent.Project}
	}
	return glabOK(jsonResponse(map[string]any{
		"id":                                    r.ID,
		"forked_from_project":                   forkedFrom,
		"full_name":                             r.Project,
		"path_with_namespace":                   r.Project,
		"merge_method":                          settings.MergeMethod,
		"squash_option":                         settings.SquashOption,
		"remove_source_branch_after_merge":      settings.DeleteBranchOnMerge,
		"only_allow_merge_if_pipeline_succeeds": settings.PipelineMustSucceed,
		"only_allow_merge_if_all_discussions_are_resolved": settings.DiscussionsMustResolve,
		"merge_trains_enabled":                             settings.MergeTrains,
		"permissions": map[string]any{
			"project_access": direct,
			"group_access":   nil,
		},
	}))
}

// glabProjectAccess answers ProjectAccess(fullPath): project(fullPath) {
// maxAccessLevel { integerValue } }, the viewer's role however it was
// granted ("Maximum access level of the current user in the project.").
// A project not on the host is a null project.
func glabProjectAccess(e *Engine, c *call, v graphQLVars) response {
	fullPath, err := v.str("fullPath")
	if err != nil {
		return unhandled("GitLab project access read: %v", err)
	}
	r := e.repoOn("gitlab", c.http.host, fullPath)
	if r == nil {
		return graphQLData(map[string]any{"project": nil})
	}
	return graphQLData(map[string]any{"project": map[string]any{
		"maxAccessLevel": map[string]any{"integerValue": gitlabRoles[r.Merge.Permission]},
	}})
}

func glabDiscussions(e *Engine, c *call, m []string) response {
	_, p, fail, ok := e.glabMRFrom(c, m)
	if !ok {
		return fail
	}
	_, perPage, page, err := glabPage(m[3])
	if err != nil {
		return unhandled("%v", err)
	}
	discussions := gitlabDiscussions(p)
	items, next := paginate(discussions, perPage, page)
	return glabOK(jsonResponse(items), "X-Next-Page: "+next, "X-Page: "+strconv.Itoa(page))
}

func gitlabDiscussions(p *Pull) []map[string]any {
	out := make([]map[string]any, 0, len(p.Threads)+len(p.Comments))
	for _, thread := range p.Threads {
		// A thread on no file is a general one (glabCreateDiscussion).
		if thread.Path == "" {
			notes := make([]map[string]any, 0, len(thread.Comments))
			for _, comment := range thread.Comments {
				notes = append(notes, gitlabNote(comment, map[string]any{"type": "DiscussionNote", "resolvable": true, "resolved": thread.Resolved}))
			}
			out = append(out, map[string]any{"id": thread.ID, "individual_note": false, "notes": notes})
			continue
		}
		headSHA := p.HeadSHA
		if thread.Outdated {
			headSHA = p.BaseSHA
		}
		position := map[string]any{
			"base_sha":      p.BaseSHA,
			"start_sha":     p.StartSHA,
			"head_sha":      headSHA,
			"old_path":      stringsx.FirstNonEmpty(thread.OldPath, thread.Path),
			"new_path":      thread.Path,
			"position_type": "text",
			"old_line":      nil,
			"new_line":      nil,
		}
		lineKey := "new_line"
		if thread.Side == "left" {
			lineKey = "old_line"
		}
		if thread.Side == "file" {
			position["position_type"] = "file"
		} else {
			position[lineKey] = *thread.Line
			if thread.OldLine != nil {
				position["old_line"] = *thread.OldLine
			}
		}
		if thread.StartLine != nil {
			position["line_range"] = gitlabLineRange(p, thread)
		}
		notes := make([]map[string]any, 0, len(thread.Comments))
		for _, comment := range thread.Comments {
			notes = append(notes, gitlabNote(comment, map[string]any{
				"type": "DiffNote", "position": position, "resolvable": true, "resolved": thread.Resolved,
				"suggestions": gitlabNoteSuggestions(p, &thread, comment),
			}))
		}
		out = append(out, map[string]any{"id": thread.ID, "individual_note": false, "notes": notes})
	}
	// A conversation comment is its own discussion until a reply joins it.
	for _, comment := range p.Comments {
		notes := []map[string]any{gitlabNote(comment, map[string]any{"resolvable": false})}
		for _, reply := range comment.Replies {
			notes = append(notes, gitlabNote(reply, map[string]any{"resolvable": false}))
		}
		out = append(out, map[string]any{
			"id":              gitlabConversationID(comment),
			"individual_note": len(comment.Replies) == 0,
			"notes":           notes,
		})
	}
	// The system notes, oldest first, each its own discussion.
	events := slices.Clone(p.Events)
	slices.SortStableFunc(events, func(a, b Event) int {
		at, _ := time.Parse(time.RFC3339, a.At)
		bt, _ := time.Parse(time.RFC3339, b.At)
		return at.Compare(bt)
	})
	for _, event := range events {
		note := gitlabNote(Comment{ID: event.ID, Author: event.Actor, AuthorName: event.ActorName, Body: gitlabNoteBody(event), CreatedAt: event.At}, map[string]any{"resolvable": false})
		note["system"] = true
		out = append(out, map[string]any{"id": fmt.Sprintf("%040x", event.ID), "individual_note": true, "notes": []map[string]any{note}})
	}
	return out
}

// gitlabNoteBody is an event's system note in the phrasing GitLab writes
// (app/services/system_notes/; docs/references/forge-api-measurements.md).
func gitlabNoteBody(event Event) string {
	switch event.Train {
	case gitlabTrainAdded:
		if event.Ref == "1" {
			return "started a [merge train](https://gitlab.com/-/merge_trains)"
		}
		return "added this merge request to the [merge train](https://gitlab.com/-/merge_trains) at position " + event.Ref
	case gitlabTrainScheduled:
		return "enabled automatic add to merge train when checks pass"
	case gitlabTrainRemoved:
		return "removed this merge request from the merge train"
	case gitlabTrainUnscheduled:
		return "cancelled automatic add to merge train"
	}
	switch event.Kind {
	case "approved":
		return "approved this merge request"
	case "unapproved":
		return "unapproved this merge request"
	case "marked_draft":
		return "marked this merge request as **draft**"
	case "marked_ready":
		return "marked this merge request as **ready**"
	case "auto_merge_set":
		return "enabled an automatic merge when all merge checks for " + event.Ref + " pass"
	case "auto_merge_canceled":
		if event.Text != "" {
			return "aborted the automatic merge because " + event.Text
		}
		return "canceled the automatic merge"
	case "base_changed":
		return "changed target branch from `" + event.Text + "` to `" + event.Ref + "`"
	case "review_requested":
		var names []string
		for _, name := range strings.Split(event.Ref, ",") {
			if name = strings.TrimSpace(name); name != "" {
				names = append(names, "@"+name)
			}
		}
		switch len(names) {
		case 0, 1:
			return "requested review from " + strings.Join(names, "")
		case 2:
			return "requested review from " + names[0] + " and " + names[1]
		}
		return "requested review from " + strings.Join(names[:len(names)-1], ", ") + ", and " + names[len(names)-1]
	}
	// merged, closed, reopened: the notes of a GitLab from before state
	// changes became resource events.
	return event.Kind
}

// gitlabUser is GitLab's user summary, which always carries a name.
func gitlabUser(username, name string) map[string]any {
	return map[string]any{"username": username, "name": name}
}

func gitlabNote(comment Comment, extra map[string]any) map[string]any {
	note := map[string]any{
		"id":         comment.ID,
		"body":       comment.Body,
		"system":     false,
		"created_at": comment.CreatedAt,
		"updated_at": cmp.Or(comment.EditedAt, comment.CreatedAt),
		"author":     gitlabUser(comment.Author, comment.AuthorName),
	}
	for key, value := range extra {
		note[key] = value
	}
	return note
}

// glabMRList answers the merge request lists the app makes, of the
// project the path names: the MRs from a source branch name, open or in
// any state (a fork's included, as source_branch matches them), recently
// merged MRs, the MRs in any state a title search finds, and named MRs in
// any state (iids[] with state=all). Items are the full view; a state
// list answers its X-Total.
func glabMRList(e *Engine, c *call, m []string) response {
	r, fail, ok := e.glabProject(c, m[1])
	if !ok {
		return fail
	}
	query, perPage, page, err := glabPage(m[2], "state", "source_branch", "search", "in", "order_by", "sort", "iids[]", "updated_after", "updated_before")
	if err != nil {
		return unhandled("%v", err)
	}
	if iids, named := query["iids[]"]; named {
		return e.glabMRsByIID(r, query, iids, perPage, page)
	}
	order := query.Get("order_by")
	if order != "" && order != "updated_at" {
		return unhandled("order_by=%q is not implemented", order)
	}
	sortOrder := query.Get("sort")
	if sortOrder != "" && sortOrder != "desc" && sortOrder != "asc" {
		return unhandled("sort=%q is not implemented", sortOrder)
	}
	if sortOrder == "asc" && order != "updated_at" {
		return unhandled("sort=asc without order_by=updated_at is not implemented")
	}
	updated, err := glabUpdatedFilter(query)
	if err != nil {
		return unhandled("%v", err)
	}
	state := query.Get("state")
	if state != "opened" && state != "merged" && state != "all" {
		return unhandled("state=%q is not implemented", state)
	}
	branch := query.Get("source_branch")
	// search matches the title and description, case ignored, anywhere in
	// the text (GitLab's ILIKE), narrowed by in.
	search := strings.ToLower(query.Get("search"))
	in := query.Get("in")
	if in != "" && in != "title" {
		return unhandled("in=%q is not implemented", in)
	}
	var matches []map[string]any
	// Fixture order is creation order, the API's default newest first;
	// updated_at orders by update time, a tie newest in fixture order
	// first (historyOrder).
	pulls := make([]*Pull, 0, len(r.Pulls))
	for i := len(r.Pulls) - 1; i >= 0; i-- {
		pulls = append(pulls, &r.Pulls[i])
	}
	if order == "updated_at" {
		pulls = historyOrder(r)
		if sortOrder == "asc" {
			slices.Reverse(pulls)
		}
	}
	for _, p := range pulls {
		if (state != "all" && gitlabStates[p.State] != state) || (branch != "" && p.HeadRef != branch) || !updated(p) {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(p.Title), search) && (in == "title" || !strings.Contains(strings.ToLower(p.Body), search)) {
			continue
		}
		matches = append(matches, e.gitlabMRListItem(r, p))
	}
	items, next := paginate(matches, perPage, page)
	if items == nil {
		items = []map[string]any{}
	}
	return glabOK(jsonResponse(items), "X-Next-Page: "+next, "X-Total: "+strconv.Itoa(len(matches)))
}

// glabBranchList answers the project's branches (Repo.branchNames) whose
// name holds search, case ignored, as GitLab's Branches API matches it
// (measured), in pages with X-Next-Page. Each carries the name, the one
// field the app reads. GitLab's ^ and $ anchors are not implemented.
func glabBranchList(e *Engine, c *call, m []string) response {
	r, fail, ok := e.glabProject(c, m[1])
	if !ok {
		return fail
	}
	query, perPage, page, err := glabPage(m[2], "search")
	if err != nil {
		return unhandled("%v", err)
	}
	search := query.Get("search")
	if strings.HasPrefix(search, "^") || strings.HasSuffix(search, "$") {
		return unhandled("branch search %q: anchors are not implemented", search)
	}
	var matches []map[string]any
	for _, branch := range r.branchNames() {
		if strings.Contains(strings.ToLower(branch), strings.ToLower(search)) {
			matches = append(matches, map[string]any{"name": branch})
		}
	}
	items, next := paginate(matches, perPage, page)
	if items == nil {
		items = []map[string]any{}
	}
	return glabOK(jsonResponse(items), "X-Next-Page: "+next, "X-Page: "+strconv.Itoa(page))
}

// glabMRsByIID answers the merge requests iids names, in any state, newest
// first. An iid the project does not have is absent, as GitLab answers it.
func (e *Engine) glabMRsByIID(r *Repo, query url.Values, iids []string, perPage, page int) response {
	if state := query.Get("state"); state != "all" {
		return unhandled("iids[] with state=%q is not implemented", state)
	}
	for _, key := range []string{"source_branch", "order_by", "sort", "updated_after", "updated_before"} {
		if query.Has(key) {
			return unhandled("iids[] with %s is not implemented", key)
		}
	}
	wanted := make(map[int]bool, len(iids))
	for _, raw := range iids {
		iid, err := strconv.Atoi(raw)
		if err != nil || iid <= 0 {
			return unhandled("iids[] %q is not a positive integer", raw)
		}
		wanted[iid] = true
	}
	var matches []map[string]any
	for i := len(r.Pulls) - 1; i >= 0; i-- {
		if p := &r.Pulls[i]; wanted[p.Number] {
			matches = append(matches, e.gitlabMRListItem(r, p))
		}
	}
	items, next := paginate(matches, perPage, page)
	if items == nil {
		items = []map[string]any{}
	}
	return glabOK(jsonResponse(items), "X-Next-Page: "+next)
}

// gitlabMRListItem is one merge request as the list endpoint answers it:
// the fields the app reads of the list's basic view (measured in
// docs/references/forge-api-measurements.md). It carries no pipeline.
// Callers hold mu.
func (e *Engine) gitlabMRListItem(r *Repo, p *Pull) map[string]any {
	var mergedAt any
	if p.MergedAt != "" {
		mergedAt = p.MergedAt
	}
	source := e.headRepoID(r, p)
	return map[string]any{
		"iid":               p.Number,
		"project_id":        r.ID,
		"source_project_id": source,
		"title":             p.Title,
		"state":             gitlabStates[p.State],
		"web_url":           gitlabMRURL(r, p),
		"source_branch":     p.HeadRef,
		"target_branch":     p.BaseRef,
		"sha":               p.HeadSHA,
		"merged_at":         mergedAt,
		"author":            gitlabUser(p.Author, p.AuthorName),
		"reviewers":         gitlabReviewerList(p.Reviewers),
		"draft":             p.Draft,
		"work_in_progress":  p.Draft,
		"created_at":        p.CreatedAt,
		"updated_at":        p.UpdatedAt,
		"user_notes_count":  userNoteCount(p),
		"has_conflicts":     p.Mergeable == "conflicts",
		// blocking_discussions_resolved reads as the single merge
		// request's does.
		"blocking_discussions_resolved": !r.Merge.DiscussionsMustResolve || !gitlabUnresolved(p),
		"detailed_merge_status":         e.gitlabDetailedStatus(r, p),
	}
}

// gitlabReviewerList is a merge request's reviewers as users. GitLab's
// state on them is the account's, not a review's.
func gitlabReviewerList(logins []string) []map[string]any {
	out := make([]map[string]any, 0, len(logins))
	for _, login := range logins {
		user := gitlabUser(login, "")
		user["state"] = "active"
		out = append(out, user)
	}
	return out
}

// userNoteCount is the pull's human comments: its conversation comments
// and every comment of its review threads (GitLab user_notes_count,
// GitHub totalCommentsCount).
func userNoteCount(p *Pull) int {
	n := len(p.Comments)
	for _, thread := range p.Threads {
		n += len(thread.Comments)
	}
	return n
}

// glabPipelineJobs answers PipelineJobs(fullPath, id, after):
// project { pipeline(id) { stages, jobs(first: 100, after, retried:
// false) } } with the pipeline's stages in fixture order and its rows
// newest first, each a build, a bridge or an external commit status as
// its kind says, spelled as gitlab.com answers them. A project not on the
// host is a null project, a pipeline it lacks a null pipeline.
func glabPipelineJobs(e *Engine, c *call, v graphQLVars) response {
	fullPath, err1 := v.str("fullPath")
	gid, err2 := v.str("id")
	offset, err3 := v.cursor("after")
	if err := firstErr(err1, err2, err3); err != nil {
		return unhandled("GitLab pipeline jobs read: %v", err)
	}
	digits, ok := strings.CutPrefix(gid, "gid://gitlab/Ci::Pipeline/")
	id, err := strconv.ParseInt(digits, 10, 64)
	if !ok || err != nil {
		return unhandled("GitLab pipeline jobs read: id %q is not a pipeline gid", gid)
	}
	r := e.repoOn("gitlab", c.http.host, fullPath)
	if r == nil {
		return graphQLData(map[string]any{"project": nil})
	}
	pipeline := r.pipeline(id)
	if pipeline == nil {
		return graphQLData(map[string]any{"project": map[string]any{"pipeline": nil}})
	}
	stages := []map[string]any{}
	seen := map[string]bool{}
	for _, job := range pipeline.Jobs {
		if !seen[job.Stage] {
			seen[job.Stage] = true
			stages = append(stages, map[string]any{"name": job.Stage})
		}
	}
	// The read asks for retried: false, so a job a retry replaced is left
	// out; GitLab answers the rows newest first.
	var jobs []Job
	for _, job := range pipeline.current() {
		jobs = append(jobs, *job)
	}
	slices.SortStableFunc(jobs, func(a, b Job) int { return cmp.Compare(b.ID, a.ID) })
	nodes := make([]map[string]any, 0, len(jobs))
	for _, job := range jobs {
		nodes = append(nodes, gitlabJobNode(r, job))
	}
	out := map[string]any{
		"stages": map[string]any{"nodes": stages},
		"jobs":   graphQLConnection(nodes, offset, githubGraphQLPageSize),
	}
	maps.Copy(out, gitlabPipelineActionFields(r, pipeline))
	return graphQLData(map[string]any{"project": map[string]any{"pipeline": out}})
}

// gitlabJobNode is one PipelineJobs row. A build's webPath and
// detailsPath are its job page. A bridge has no webPath, and its
// detailsPath and downstreamPipeline are its downstream pipeline once
// one exists. A commit status has the job webPath GitLab gives one (no
// page) and its target URL as detailsPath.
func gitlabJobNode(r *Repo, job Job) map[string]any {
	var startedAt, duration any
	if job.StartedAt != "" {
		startedAt = job.StartedAt
		if seconds, ok := jobSeconds(job); ok {
			duration = int(seconds)
		}
	}
	jobPath := fmt.Sprintf("/%s/-/jobs/%d", r.Project, job.ID)
	node := map[string]any{
		"name":               job.Name,
		"status":             strings.ToUpper(job.Status),
		"allowFailure":       job.AllowFailure,
		"duration":           duration,
		"startedAt":          startedAt,
		"stage":              map[string]any{"name": job.Stage},
		"downstreamPipeline": nil,
	}
	var details any
	switch job.Kind {
	case JobKindBridge:
		node["id"] = fmt.Sprintf("gid://gitlab/Ci::Bridge/%d", job.ID)
		node["webPath"] = nil
		if job.Downstream != "" {
			details = job.Downstream
			node["downstreamPipeline"] = map[string]any{"path": job.Downstream}
		}
	case JobKindExternal:
		node["id"] = fmt.Sprintf("gid://gitlab/GenericCommitStatus/%d", job.ID)
		node["webPath"] = jobPath
		if job.TargetURL != "" {
			details = job.TargetURL
		}
	default:
		node["id"] = fmt.Sprintf("gid://gitlab/Ci::Build/%d", job.ID)
		node["webPath"] = jobPath
		details = jobPath
	}
	node["detailedStatus"] = map[string]any{"detailsPath": details}
	maps.Copy(node, gitlabJobActionFields(r, job))
	return node
}

func jobSeconds(job Job) (float64, bool) {
	started, err1 := time.Parse(time.RFC3339, job.StartedAt)
	completed, err2 := time.Parse(time.RFC3339, job.CompletedAt)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return completed.Sub(started).Seconds(), true
}

func glabJobTrace(e *Engine, c *call, m []string) response {
	r, fail, ok := e.glabProject(c, m[1])
	if !ok {
		return fail
	}
	id, _ := strconv.ParseInt(m[2], 10, 64)
	job := r.job(id)
	// A bridge or a commit status has no trace.
	if job == nil || job.Kind != "" || job.StartedAt == "" || job.LogWithheld {
		return glabNotFound("Job")
	}
	resp := glabOK(response{ranges: rangeTrace}, "Content-Type: text/plain")
	if job.Status == "running" {
		// A running trace ignores Range: every answer is the whole body.
		resp.ranges = rangeIgnored
	}
	if job.Synthetic == nil {
		resp.body = bytesBody(job.Log)
		return resp
	}
	units := -1
	if job.Status == "running" {
		// Each request of a running trace serves GrowLines more than the
		// one before it.
		served := e.traceRequests[job.ID]
		e.traceRequests[job.ID] = served + 1
		units = min(job.Synthetic.RunningLines+served*job.Synthetic.GrowLines, syntheticUnits("gitlab", job.Synthetic))
	}
	resp.body = newSyntheticBody("gitlab", job, units)
	resp.etag = syntheticETag("gitlab", job, units)
	return resp
}

func glabUpload(e *Engine, c *call, m []string) response {
	r, fail, ok := e.glabProject(c, m[1])
	if !ok {
		return fail
	}
	name, err := url.PathUnescape(m[3])
	if err != nil {
		return unhandled("upload name %q is not path-escaped", m[3])
	}
	for _, attachment := range r.Attachments {
		if attachment.Secret == m[2] && attachment.Filename == name {
			return glabOK(response{stdout: slices.Clone(attachment.content)}, "Content-Type: "+attachment.ContentType)
		}
	}
	return glabNotFound("File")
}

// glabMRCreate answers `glab mr create --title T --description D --yes
// --no-editor [--target-branch B] [--draft]` with the new merge request's
// URL. The app always passes --yes and --no-editor, the non-interactive
// spelling; without them glab would prompt, which this fake cannot. A draft
// gets GitLab's "Draft: " title prefix. GitLab refuses a second open merge
// request from the same source branch.
func glabMRCreate(e *Engine, c *call) response {
	if len(c.positional) != 0 {
		return unhandled("mr create takes no positional arguments")
	}
	if !c.has("yes") || !c.has("no-editor") {
		return unhandled("mr create without --yes and --no-editor prompts")
	}
	if !c.has("title") || !c.has("description") {
		return unhandled("mr create without --title and --description prompts")
	}
	r, head, err := e.createTarget("gitlab", c)
	if err != nil {
		return response{exit: 1, stderr: err.Error() + "\n"}
	}
	req := createRequest{title: c.flag("title"), body: c.flag("description"), base: stringsx.FirstNonEmpty(c.flag("target-branch"), defaultBaseRef), draft: c.has("draft")}
	if strings.TrimSpace(req.title) == "" {
		return response{exit: 1, stderr: "failed to create merge request: 400 {message: {title: [can't be blank]}}\n"}
	}
	if req.draft {
		req.title = "Draft: " + req.title
	}
	if head.Branch == req.base {
		return response{exit: 1, stderr: "failed to create merge request: 400 {message: [You can't use same project/branch for source and target]}\n"}
	}
	for i := range r.Pulls {
		if p := &r.Pulls[i]; p.State == "open" && p.HeadRef == head.Branch {
			return response{exit: 1, stderr: fmt.Sprintf("failed to create merge request: 409 {message: [Another open merge request already exists for this source branch: !%d]}\n", p.Number)}
		}
	}
	pull, err := e.addPull(r, head, req)
	if err != nil {
		return response{exit: 1, stderr: "ao-mockforge: " + err.Error() + "\n"}
	}
	return response{stdout: []byte(gitlabMRURL(r, pull) + "\n")}
}

// glabStatus is a GitLab REST refusal: status and {"message": message}.
func glabStatus(status int, message string) response {
	out, _ := json.Marshal(map[string]any{"message": message})
	return response{stdout: out, stderr: message, status: status, header: http.Header{"Content-Type": {"application/json"}}}
}

// glabNow is the time an action happens, as GitLab spells it.
func glabNow() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// glabSHAMismatch is GitLab's 409 for a sha that is not the head.
func glabSHAMismatch(p *Pull) response {
	return glabStatus(http.StatusConflict, "SHA does not match HEAD of source branch: "+p.HeadSHA)
}

// glabApprove approves the merge request as the viewer: `{sha}` pins the
// head (409 when it moved). A viewer GitLab does not take an approval
// from, the merge request's own approver included, is refused with 401,
// as is any approval on a project that requires the approver's password
// (merge.approvalPassword; the fake takes no approval_password). The
// approval joins approved_by and leaves its system note.
func glabApprove(e *Engine, c *call, m []string) response {
	var in struct {
		SHA string `json:"sha"`
	}
	if err := decodeRESTBody(c, &in, true); err != nil {
		return unhandled("%v", err)
	}
	r, p, fail, ok := e.glabMRFrom(c, m)
	if !ok {
		return fail
	}
	switch {
	case !e.gitlabCanApprove(r, p), r.Merge.ApprovalPassword:
		return glabStatus(http.StatusUnauthorized, "401 Unauthorized")
	case in.SHA != "" && in.SHA != p.HeadSHA:
		return glabSHAMismatch(p)
	}
	now := glabNow()
	p.Reviews = append(p.Reviews, Review{ID: e.ids.next(), Author: e.viewer, State: "APPROVED", SubmittedAt: now, CommitSHA: p.HeadSHA})
	// An approval replaces the viewer's change request, as on GitLab.
	p.ChangeRequests = slices.DeleteFunc(p.ChangeRequests, func(login string) bool { return strings.EqualFold(login, e.viewer) })
	p.Events = append(p.Events, Event{ID: e.ids.next(), Kind: "approved", Actor: e.viewer, At: now})
	resp := glabOK(jsonResponse(e.gitlabApprovalsJSON(r, p)))
	resp.status = http.StatusCreated
	return resp
}

// glabUnapprove withdraws the viewer's approval (404 when there is none)
// and leaves its system note.
func glabUnapprove(e *Engine, c *call, m []string) response {
	if err := noRESTBody(c); err != nil {
		return unhandled("%v", err)
	}
	r, p, fail, ok := e.glabMRFrom(c, m)
	if !ok {
		return fail
	}
	if !gitlabViewerApproved(p, e.viewer) {
		return glabStatus(http.StatusNotFound, "404 Not Found")
	}
	p.Reviews = slices.DeleteFunc(p.Reviews, func(r Review) bool { return strings.EqualFold(r.Author, e.viewer) })
	p.Events = append(p.Events, Event{ID: e.ids.next(), Kind: "unapproved", Actor: e.viewer, At: glabNow()})
	resp := glabOK(jsonResponse(e.gitlabApprovalsJSON(r, p)))
	resp.status = http.StatusCreated
	return resp
}

// gitlabArmMethod is the method an auto-merge of the project merges
// with: squash when asked, else the project's merge method.
func gitlabArmMethod(r *Repo, squash bool) string {
	switch {
	case squash:
		return "squash"
	case r.Merge.MergeMethod == "ff":
		return "rebase"
	}
	return "merge"
}

// glabMerge answers `PUT .../merge` with `{sha, squash,
// should_remove_source_branch, auto_merge, merge_when_pipeline_succeeds}`,
// either auto-merge key alone or both together.
// A merge request that is not open is refused with 405, a viewer who
// cannot merge with 401, a moved head with 409. Auto-merge on a merge
// request that cannot merge yet arms it (the system note names the head)
// and answers it with merge_when_pipeline_succeeds; a conflict refuses
// it (405). A mergeable merge request merges now, auto-merge asked or
// not: merged by the viewer now with a new merge commit (and a squash
// commit when squashed), its source branch removed when asked. Anything
// else that cannot merge is refused with 405.
func glabMerge(e *Engine, c *call, m []string) response {
	var in struct {
		SHA                       string `json:"sha"`
		Squash                    *bool  `json:"squash"`
		ShouldRemoveSourceBranch  *bool  `json:"should_remove_source_branch"`
		AutoMerge                 bool   `json:"auto_merge"`
		MergeWhenPipelineSucceeds bool   `json:"merge_when_pipeline_succeeds"`
		// The edited commit messages GitLab takes for the merge; the
		// invocation records what was sent.
		MergeCommitMessage  *string `json:"merge_commit_message"`
		SquashCommitMessage *string `json:"squash_commit_message"`
	}
	if err := decodeRESTBody(c, &in, true); err != nil {
		return unhandled("%v", err)
	}
	r, p, fail, ok := e.glabMRFrom(c, m)
	if !ok {
		return fail
	}
	switch {
	case p.State != "open":
		return glabStatus(http.StatusMethodNotAllowed, "405 Method Not Allowed")
	case gitlabRoles[r.Merge.Permission] < gitlabRoles["developer"]:
		return glabStatus(http.StatusUnauthorized, "401 Unauthorized")
	case in.SHA != "" && in.SHA != p.HeadSHA:
		return glabSHAMismatch(p)
	}
	squash := p.squash
	switch {
	case r.Merge.SquashOption == "always":
		squash = true
	case r.Merge.SquashOption == "never":
		squash = false
	case in.Squash != nil:
		squash = *in.Squash
	}
	remove := p.forceRemove
	if in.ShouldRemoveSourceBranch != nil {
		remove = *in.ShouldRemoveSourceBranch
	}
	status := e.gitlabDetailedStatus(r, p)
	if status != "mergeable" {
		if (!in.AutoMerge && !in.MergeWhenPipelineSucceeds) || status == "conflict" {
			return glabStatus(http.StatusMethodNotAllowed, "405 Method Not Allowed")
		}
		now := glabNow()
		p.squash, p.forceRemove = squash, remove
		p.Readiness.AutoMerge = &AutoMerge{Method: gitlabArmMethod(r, squash), By: e.viewer, At: now}
		event := Event{ID: e.ids.next(), Kind: "auto_merge_set", Actor: e.viewer, At: now, Ref: p.HeadSHA}
		if r.Merge.MergeTrains {
			// The preferred strategy of a train project.
			p.Readiness.AutoMerge.Strategy, event.Ref, event.Train = gitlabStrategyAddWhenReady, "", gitlabTrainScheduled
		}
		p.Events = append(p.Events, event)
		return glabOK(jsonResponse(e.gitlabMRJSON(r, p)))
	}
	now := glabNow()
	p.squash, p.forceRemove = squash, remove
	p.State, p.MergedAt, p.MergedBy, p.ClosedAt, p.ClosedBy = "merged", now, e.viewer, now, e.viewer
	p.MergeCommitSHA = e.ids.sha()
	if squash {
		p.squashSHA = e.ids.sha()
	}
	p.Readiness.AutoMerge = nil
	if remove && p.HeadRepo == "" {
		r.deleteBranch(p.HeadRef)
	}
	return glabOK(jsonResponse(e.gitlabMRJSON(r, p)))
}

// gitlabCancelAutoMergeRelease is the release that added
// cancel_auto_merge.
var gitlabCancelAutoMergeRelease = [2]int{19, 5}

// glabCancelAutoMerge disarms an armed auto-merge (409 when none is
// armed, 403 for a viewer who cannot merge) and answers the merge request
// with its system note added. A host before 19.5 has no such route and
// answers GitLab's 404.
func glabCancelAutoMerge(e *Engine, c *call, m []string) response {
	if err := noRESTBody(c); err != nil {
		return unhandled("%v", err)
	}
	if !e.gitlabAtLeast(c.http.host, gitlabCancelAutoMergeRelease) {
		return glabStatus(http.StatusNotFound, "404 Not Found")
	}
	r, p, fail, ok := e.glabMRFrom(c, m)
	if !ok {
		return fail
	}
	switch {
	case gitlabRoles[r.Merge.Permission] < gitlabRoles["developer"]:
		return glabStatus(http.StatusForbidden, "403 Forbidden")
	case p.Readiness.AutoMerge == nil:
		return glabStatus(http.StatusConflict, "409 Conflict: Can't cancel the automatic merge")
	}
	e.cancelGitLabAutoMerge(p)
	resp := glabOK(jsonResponse(e.gitlabMRJSON(r, p)))
	resp.status = http.StatusCreated
	return resp
}

// glabCancelMergeWhenPipelineSucceeds is the deprecated cancel route every
// supported release has: 401 for a viewer who cannot merge, else 201 with
// a status hash, "error" with GitLab's 406 inside it when nothing is
// armed.
func glabCancelMergeWhenPipelineSucceeds(e *Engine, c *call, m []string) response {
	if err := noRESTBody(c); err != nil {
		return unhandled("%v", err)
	}
	r, p, fail, ok := e.glabMRFrom(c, m)
	if !ok {
		return fail
	}
	if gitlabRoles[r.Merge.Permission] < gitlabRoles["developer"] {
		return glabStatus(http.StatusUnauthorized, "401 Unauthorized")
	}
	answer := map[string]any{"status": "success"}
	if p.Readiness.AutoMerge == nil {
		answer = map[string]any{"status": "error", "message": "Can't cancel the automatic merge", "http_status": 406}
	} else {
		e.cancelGitLabAutoMerge(p)
	}
	resp := glabOK(jsonResponse(answer))
	resp.status = http.StatusCreated
	return resp
}

// cancelGitLabAutoMerge disarms p's auto-merge with its system note; a
// car leaves its train, as AutoMerge::MergeTrainService#cancel destroys
// it.
func (e *Engine) cancelGitLabAutoMerge(p *Pull) {
	event := Event{ID: e.ids.next(), Kind: "auto_merge_canceled", Actor: e.viewer, At: glabNow()}
	switch p.Readiness.AutoMerge.Strategy {
	case gitlabStrategyMergeTrain:
		event.Train = gitlabTrainRemoved
	case gitlabStrategyAddWhenReady:
		event.Train = gitlabTrainUnscheduled
	}
	p.Readiness.AutoMerge = nil
	p.Events = append(p.Events, event)
}

// glabRebase rebases the source branch onto the target: 202
// {"rebase_in_progress": true}, the head moved to a new commit and no
// longer behind. A viewer who cannot push, or a merge request that is
// not open, is refused with 403.
func glabRebase(e *Engine, c *call, m []string) response {
	if err := noRESTBody(c); err != nil {
		return unhandled("%v", err)
	}
	r, p, fail, ok := e.glabMRFrom(c, m)
	if !ok {
		return fail
	}
	if p.State != "open" || gitlabRoles[r.Merge.Permission] < gitlabRoles["developer"] {
		return glabStatus(http.StatusForbidden, "403 Forbidden - Cannot push to source branch")
	}
	p.HeadSHA = e.ids.sha()
	p.Readiness.Behind = false
	resp := glabOK(jsonResponse(map[string]any{"rebase_in_progress": true}))
	resp.status = http.StatusAccepted
	return resp
}
