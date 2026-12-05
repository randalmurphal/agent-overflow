package forgefake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"agent-overflow/internal/stringsx"
)

// GitHub handlers. The PR reads, open and merged lists, the thread
// resolve mutation and the merge actions are GraphQL operations
// (github_graphql.go); the REST routes here serve repository identity, a
// run's jobs, job logs, attachments, review submission, the head branch
// delete and the viewer's own user, and `gh pr create` is the one gh
// command the app runs.

var githubMergeable = map[string]string{"clean": "MERGEABLE", "conflicts": "CONFLICTING", "checking": "UNKNOWN"}

func githubPullURL(r *Repo, p *Pull) string {
	return fmt.Sprintf("https://%s/%s/pull/%d", r.Host, r.Project, p.Number)
}

func ghMeta(e *Engine, c *call, _ []string) response {
	return jsonResponse(map[string]any{"installed_version": e.githubHostVersion(c.http.host)})
}

// ghRunJobs answers the REST jobs list of a workflow run: snake_case,
// lowercase states, null for an absent time, paginated by per_page (30 by
// default, at most 100) and page with a Link rel="next" to the following
// page on the fake's own listener.
func ghRunJobs(e *Engine, c *call, m []string) response {
	query, perPage, page, err := glabPage(m[3])
	if err != nil {
		return unhandled("%v", err)
	}
	if query.Get("per_page") == "" {
		perPage = 30
	}
	r := e.repoOn("github", c.http.host, m[1])
	if r == nil {
		return ghHTTPNotFound()
	}
	runID, _ := strconv.ParseInt(m[2], 10, 64)
	pipeline := r.pipeline(runID)
	if pipeline == nil {
		return ghHTTPNotFound()
	}
	// The list answers the run's latest attempt: a job a re-run replaced
	// is left out.
	jobs := make([]map[string]any, 0, len(pipeline.Jobs))
	for _, current := range pipeline.current() {
		job := *current
		status, conclusion := githubRESTState(job.Status)
		steps := make([]map[string]any, 0, len(job.Steps))
		for _, step := range job.Steps {
			stepStatus, stepConclusion := githubRESTState(step.Status)
			steps = append(steps, map[string]any{
				"number":       step.Number,
				"name":         step.Name,
				"status":       stepStatus,
				"conclusion":   stepConclusion,
				"started_at":   githubRESTTime(step.StartedAt),
				"completed_at": githubRESTTime(step.CompletedAt),
			})
		}
		jobs = append(jobs, map[string]any{
			"id":           job.ID,
			"run_id":       pipeline.ID,
			"name":         job.Name,
			"status":       status,
			"conclusion":   conclusion,
			"started_at":   githubRESTTime(job.StartedAt),
			"completed_at": githubRESTTime(job.CompletedAt),
			"html_url":     githubJobURL(r, pipeline, job),
			"steps":        steps,
		})
	}
	items, next := paginate(jobs, perPage, page)
	resp := jsonResponse(map[string]any{"total_count": len(jobs), "jobs": items})
	if next != "" {
		query.Set("per_page", strconv.Itoa(perPage))
		query.Set("page", next)
		link := fmt.Sprintf("%s/github/rest/repos/%s/actions/runs/%d/jobs?%s", c.http.base, r.Project, pipeline.ID, query.Encode())
		resp.header.Set("Link", "<"+link+`>; rel="next"`)
	}
	return resp
}

// githubRESTState spells a job status as the REST API's (status,
// conclusion): lowercase, conclusion null until completed.
func githubRESTState(status string) (string, any) {
	state, conclusion := githubCheckState(status)
	if conclusion == "" {
		return strings.ToLower(state), nil
	}
	return strings.ToLower(state), strings.ToLower(conclusion)
}

// githubRESTTime is the REST API's spelling of a time: null when absent.
func githubRESTTime(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// pipeline is the repository's pipeline with id: a pull's or one of its
// Pipelines.
func (r *Repo) pipeline(id int64) *Pipeline {
	for _, pipeline := range r.pipelines() {
		if pipeline.ID == id {
			return pipeline
		}
	}
	return nil
}

func (r *Repo) job(id int64) *Job {
	for _, pipeline := range r.pipelines() {
		for j := range pipeline.Jobs {
			if pipeline.Jobs[j].ID == id {
				return &pipeline.Jobs[j]
			}
		}
	}
	return nil
}

// githubCheckState spells a job status as GraphQL's CheckRun (status,
// conclusion); the conclusion is empty until the run completes.
func githubCheckState(status string) (string, string) {
	switch status {
	case "running":
		return "IN_PROGRESS", ""
	case "pending":
		return "QUEUED", ""
	case "failed":
		return "COMPLETED", "FAILURE"
	case "skipped":
		return "COMPLETED", "SKIPPED"
	case "canceled":
		return "COMPLETED", "CANCELLED"
	default:
		return "COMPLETED", "SUCCESS"
	}
}

func githubJobURL(r *Repo, pipeline *Pipeline, job Job) string {
	return fmt.Sprintf("https://%s/%s/actions/runs/%d/job/%d", r.Host, r.Project, pipeline.ID, job.ID)
}

func ghJobLogs(e *Engine, c *call, m []string) response {
	r := e.repoOn("github", c.http.host, m[1])
	id, _ := strconv.ParseInt(m[2], 10, 64)
	var job *Job
	if r != nil {
		job = r.job(id)
	}
	// The real endpoint answers 404 until the job's log blob exists, in
	// practice once the job completed (LogWithheld), and for a queued job.
	// A running job with a log is the window where the jobs API still
	// reports a completed job running.
	if job == nil || job.StartedAt == "" || job.Status == "pending" || job.LogWithheld {
		return ghHTTPNotFound()
	}
	resp := response{header: http.Header{"Content-Type": {"text/plain; charset=utf-8"}}, ranges: rangeBlob}
	if job.Synthetic != nil {
		resp.body = newSyntheticBody("github", job, -1)
		resp.etag = syntheticETag("github", job, -1)
		return resp
	}
	// The real endpoint prepends a UTF-8 byte order mark.
	resp.body = bytesBody(append([]byte("\xef\xbb\xbf"), job.Log...))
	return resp
}

// ghAttachment serves a GitHub attachment by its request URL. The URL is
// not scoped to a repository, so every seeded GitHub repository is
// searched.
func ghAttachment(e *Engine, c *call, m []string) response {
	for _, key := range sortedKeys(e.repos) {
		r := e.repos[key]
		if r.Forge != "github" {
			continue
		}
		for _, attachment := range r.Attachments {
			if attachment.URL == m[0] {
				return response{stdout: slices.Clone(attachment.content)}
			}
		}
	}
	return ghHTTPNotFound()
}

func ghHTTPNotFound() response {
	return response{
		stdout: []byte(`{"message":"Not Found","documentation_url":"https://docs.github.com/rest","status":"404"}`),
		stderr: "404 Not Found",
		status: http.StatusNotFound,
		header: http.Header{"Content-Type": {"application/json; charset=utf-8"}},
	}
}

func jsonResponse(value any) response {
	out, err := json.Marshal(value)
	if err != nil {
		return response{exit: 1, stderr: "ao-mockforge: encode answer: " + err.Error() + "\n"}
	}
	return response{stdout: append(out, '\n'), header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}}
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// diffFile is one file's line counts in a unified diff.
type diffFile struct{ Additions, Deletions int }

type diffCounts struct{ additions, deletions int }

func diffFiles(diff string) []diffFile {
	out := []diffFile{}
	var current *diffFile
	inHunk := false
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			out = append(out, diffFile{})
			current = &out[len(out)-1]
			inHunk = false
		case current == nil:
		case strings.HasPrefix(line, "@@"):
			inHunk = true
		case inHunk && strings.HasPrefix(line, "+"):
			current.Additions++
		case inHunk && strings.HasPrefix(line, "-"):
			current.Deletions++
		}
	}
	return out
}

func diffTotals(diff string) diffCounts {
	var totals diffCounts
	for _, file := range diffFiles(diff) {
		totals.additions += file.Additions
		totals.deletions += file.Deletions
	}
	return totals
}

// ghPRCreate answers `gh pr create --title T --body B [--base B] [--draft]`
// with the new pull request's URL. Without a terminal gh refuses a call
// missing either --title or --body, a head that is the base, and a head
// that already has an open pull request into the base.
func ghPRCreate(e *Engine, c *call) response {
	if len(c.positional) != 0 {
		return unhandled("pr create takes no positional arguments")
	}
	if !c.has("title") || !c.has("body") {
		return response{exit: 1, stderr: "must provide `--title` and `--body` (or `--fill` or `fill-first` or `--fillverbose`) when not running interactively\n"}
	}
	r, head, err := e.createTarget("github", c)
	if err != nil {
		return response{exit: 1, stderr: err.Error() + "\n"}
	}
	req := createRequest{title: c.flag("title"), body: c.flag("body"), base: stringsx.FirstNonEmpty(c.flag("base"), defaultBaseRef), draft: c.has("draft")}
	if strings.TrimSpace(req.title) == "" {
		return response{exit: 1, stderr: "GraphQL: Title can't be blank (createPullRequest)\n"}
	}
	if head.Branch == req.base {
		return response{exit: 1, stderr: fmt.Sprintf("GraphQL: No commits between %s and %s (createPullRequest)\n", req.base, head.Branch)}
	}
	if existing := r.openPullFor(head.Branch, req.base); existing != nil {
		return response{exit: 1, stderr: fmt.Sprintf("a pull request for branch %q into branch %q already exists:\n%s\n", head.Branch, req.base, githubPullURL(r, existing))}
	}
	pull, err := e.addPull(r, head, req)
	if err != nil {
		return response{exit: 1, stderr: "ao-mockforge: " + err.Error() + "\n"}
	}
	return response{stdout: []byte(githubPullURL(r, pull) + "\n")}
}

// githubReviewEvents maps a REST review event to the state it submits.
var githubReviewEvents = map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}

// ghPullReview submits a review: `{event, body?, commit_id?}`. The review
// is the viewer's, pinned to commit_id (the head when omitted), and is
// the pull's latest review and its newest timeline item. Each of its
// `comments` ({path, body, line, side, start_line?, start_side?}) opens a
// review thread on that line, the viewer's. GitHub refuses the author's
// own approval or change request, a change request or comment without a
// body, and a line comment without a path, body, line or side (422). The
// fake does not check that the line is in the pull's diff.
func ghPullReview(e *Engine, c *call, m []string) response {
	var in struct {
		Event    string                `json:"event"`
		Body     string                `json:"body"`
		CommitID string                `json:"commit_id"`
		Comments []ghReviewLineComment `json:"comments"`
	}
	if err := decodeRESTBody(c, &in, false); err != nil {
		return unhandled("%v", err)
	}
	state, ok := githubReviewEvents[in.Event]
	if !ok {
		return unhandled("review event %q is not APPROVE, REQUEST_CHANGES or COMMENT", in.Event)
	}
	r := e.repoOn("github", c.http.host, m[1])
	if r == nil {
		return ghHTTPNotFound()
	}
	number, _ := strconv.Atoi(m[2])
	p := r.pull(number)
	if p == nil {
		return ghHTTPNotFound()
	}
	commit := stringsx.FirstNonEmpty(in.CommitID, p.HeadSHA)
	switch {
	case in.CommitID != "" && !gitSHA.MatchString(in.CommitID):
		return ghUnprocessable("commit_id is not part of the pull request")
	case state != "COMMENTED" && strings.EqualFold(p.Author, e.viewer):
		verb := map[string]string{"APPROVED": "approve", "CHANGES_REQUESTED": "request changes on"}[state]
		return ghUnprocessable("Can not " + verb + " your own pull request")
	case state != "APPROVED" && strings.TrimSpace(in.Body) == "" && len(in.Comments) == 0:
		return ghUnprocessable("Body is required for this review event")
	}
	review := Review{ID: e.ids.next(), Author: e.viewer, State: state, Body: in.Body, SubmittedAt: githubNow(), CommitSHA: commit}
	threads := make([]Thread, 0, len(in.Comments))
	for _, comment := range in.Comments {
		thread, reason := comment.thread(e)
		if reason != "" {
			return ghUnprocessable(reason)
		}
		thread.Comments[0].Review = review.ID
		threads = append(threads, thread)
	}
	p.Threads = append(p.Threads, threads...)
	p.Reviews = append(p.Reviews, review)
	// A review answers the reviewer's request.
	p.Reviewers = slices.DeleteFunc(p.Reviewers, func(login string) bool { return strings.EqualFold(login, review.Author) })
	return jsonResponse(map[string]any{
		"id":           review.ID,
		"node_id":      githubReviewNodeID(review.ID),
		"user":         map[string]any{"login": review.Author},
		"body":         review.Body,
		"state":        review.State,
		"commit_id":    review.CommitSHA,
		"submitted_at": review.SubmittedAt,
		"html_url":     fmt.Sprintf("%s#pullrequestreview-%d", githubPullURL(r, p), review.ID),
	})
}

var gitSHA = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// ghReviewLineComment is one line comment of a submitted review.
type ghReviewLineComment struct {
	Path      string `json:"path"`
	Body      string `json:"body"`
	Line      int    `json:"line"`
	Side      string `json:"side"`
	StartLine *int   `json:"start_line"`
	StartSide string `json:"start_side"`
}

// thread is the review thread the comment opens, or GitHub's reason to
// refuse it.
func (in ghReviewLineComment) thread(e *Engine) (Thread, string) {
	side := map[string]string{"RIGHT": "right", "LEFT": "left"}[in.Side]
	switch {
	case strings.TrimSpace(in.Path) == "" || strings.TrimSpace(in.Body) == "":
		return Thread{}, "path and body are required for a review comment"
	case in.Line <= 0 || side == "":
		return Thread{}, "line and side (LEFT or RIGHT) are required for a review comment"
	case in.StartLine != nil && (*in.StartLine <= 0 || *in.StartLine > in.Line || in.StartSide != in.Side):
		return Thread{}, "start_line must precede line on the same side"
	case in.StartLine == nil && in.StartSide != "":
		return Thread{}, "start_side needs start_line"
	}
	line := in.Line
	return Thread{
		ID: fmt.Sprintf("PRRT_ao%d", e.ids.next()), Path: in.Path, Line: &line, StartLine: in.StartLine, Side: side,
		Comments: []Comment{{ID: e.ids.next(), Author: e.viewer, Body: in.Body, CreatedAt: githubNow()}},
	}, ""
}

// ghUnprocessable is GitHub REST's 422 with the reason in errors.
func ghUnprocessable(reason string) response {
	out, _ := json.Marshal(map[string]any{"message": "Unprocessable Entity", "errors": []string{reason}, "status": "422"})
	return response{stdout: out, stderr: "422 " + reason, status: http.StatusUnprocessableEntity, header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}}
}

// ghDeleteBranch deletes refs/heads/B, each path segment escaped: 204
// while a pull names the branch and it is not deleted yet, then 422
// "Reference does not exist", as for a branch the repository never had.
func ghDeleteBranch(e *Engine, c *call, m []string) response {
	if err := noRESTBody(c); err != nil {
		return unhandled("%v", err)
	}
	r := e.repoOn("github", c.http.host, m[1])
	if r == nil {
		return ghHTTPNotFound()
	}
	segments := strings.Split(m[2], "/")
	for i, segment := range segments {
		name, err := url.PathUnescape(segment)
		if err != nil || name == "" {
			return unhandled("branch %q is not path-escaped segments", m[2])
		}
		segments[i] = name
	}
	branch := strings.Join(segments, "/")
	if githubRoles[r.Merge.Permission] < githubRoles["WRITE"] {
		out, _ := json.Marshal(map[string]any{"message": fmt.Sprintf("Permission to %s.git denied to %s.", r.Project, e.viewer), "status": "403"})
		return response{stdout: out, stderr: "403 permission denied", status: http.StatusForbidden, header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}}
	}
	if !r.branchExists(branch) {
		out, _ := json.Marshal(map[string]any{"message": "Reference does not exist", "documentation_url": "https://docs.github.com/rest/git/refs#delete-a-reference", "status": "422"})
		return response{stdout: out, stderr: "422 Reference does not exist", status: http.StatusUnprocessableEntity, header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}}
	}
	r.deleteBranch(branch)
	return response{status: http.StatusNoContent}
}

// forgeUser answers `GET user` on either forge with the fixture's viewer,
// which the transport reads to tell a refused action from a dead login.
func forgeUser(e *Engine, c *call, _ []string) response {
	if c.cli == "glab" {
		return glabOK(jsonResponse(map[string]any{"id": 1, "username": e.viewer, "name": e.viewer, "state": "active"}))
	}
	return jsonResponse(map[string]any{"login": e.viewer, "id": 1, "type": "User"})
}
