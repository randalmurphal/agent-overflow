package forgefake

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"agent-overflow/internal/stringsx"
)

// The project list: GitHub's search over a repository's open pull
// requests (PullsSearch), and the list fields a pull carries for it and
// for GitLab's merge request list.

// githubOpenPullsQuery is the one search the app runs; any other query
// text is unhandled.
var githubOpenPullsQuery = regexp.MustCompile(`^is:pr is:open repo:([^\s/]+/[^\s/]+)$`)

// githubSearchNotVisible is GitHub's refusal of a search naming a
// repository the login cannot see.
const githubSearchNotVisible = "The listed users and repositories cannot be searched either because the resources do not exist or you do not have permission to view them."

// ghPullsSearch answers search(type: ISSUE, query: "is:pr is:open
// repo:O/R", first: 100, after:) with the repository's open pulls, newest
// first, a page of 100 from after with their issueCount, beside the
// viewer: each with its
// opinions, first 100 review threads and the base's required approvals,
// and its head's check state while $wantChecks, which a repository whose
// token cannot read checks (tokenCannotRead) answers null beside a
// FORBIDDEN error at its path.
func ghPullsSearch(e *Engine, c *call, v graphQLVars) response {
	query, err1 := v.str("query")
	offset, err2 := v.cursor("after")
	wantChecks, err3 := v.boolean("wantChecks")
	if err := firstErr(err1, err2, err3); err != nil {
		return unhandled("PullsSearch: %v", err)
	}
	m := githubOpenPullsQuery.FindStringSubmatch(query)
	if m == nil {
		return unhandled("PullsSearch query %q is not \"is:pr is:open repo:O/R\"", query)
	}
	viewer := map[string]any{"login": e.viewer}
	r := e.repoOn("github", c.http.host, m[1])
	if r == nil {
		return jsonResponse(map[string]any{
			"data":   map[string]any{"viewer": viewer, "search": nil},
			"errors": []map[string]any{{"path": []string{"search"}, "message": githubSearchNotVisible}},
		})
	}
	nodes := []map[string]any{}
	for i := len(r.Pulls) - 1; i >= 0; i-- {
		if p := &r.Pulls[i]; p.State == "open" {
			nodes = append(nodes, e.githubSearchPull(r, p, wantChecks))
		}
	}
	page := graphQLConnection(nodes, offset, githubGraphQLPageSize)
	page["issueCount"] = len(nodes)
	var errs []map[string]any
	if wantChecks && slices.Contains(r.TokenCannotRead, tokenCannotReadChecks) {
		for i, node := range page["nodes"].([]map[string]any) {
			commit := node["commits"].(map[string]any)["nodes"].([]map[string]any)[0]["commit"].(map[string]any)
			if commit["statusCheckRollup"] != nil {
				commit["statusCheckRollup"] = nil
				errs = append(errs, map[string]any{"type": "FORBIDDEN", "message": githubFineGrainedRefusal,
					"path": []any{"search", "nodes", i, "commits", "nodes", 0, "commit", "statusCheckRollup"}})
			}
		}
	}
	return graphQLPartial(map[string]any{"viewer": viewer, "search": page}, errs)
}

// githubSearchPull is one PullsSearch node, with its head's check state
// when checks is set. Callers hold mu.
func (e *Engine) githubSearchPull(r *Repo, p *Pull, checks bool) map[string]any {
	var decision any
	if d := githubReviewDecision(r, p, e.viewer); d != "" {
		decision = d
	}
	requests := []map[string]any{}
	for _, login := range p.Reviewers {
		requests = append(requests, map[string]any{"requestedReviewer": map[string]any{"__typename": "User", "login": login}})
	}
	opinions := []map[string]any{}
	for _, review := range githubOpinions(p) {
		opinions = append(opinions, map[string]any{"state": review.State, "viewerDidAuthor": strings.EqualFold(review.Author, e.viewer)})
	}
	threads := []map[string]any{}
	for _, thread := range p.Threads {
		threads = append(threads, map[string]any{"isResolved": thread.Resolved})
	}
	// The base's required approvals, in the list's selection of it.
	var base any
	if p.State == "open" {
		ref := githubBaseRef(p)
		var rule any
		if full, ok := ref["refUpdateRule"].(map[string]any); ok {
			rule = map[string]any{"requiredApprovingReviewCount": full["requiredApprovingReviewCount"]}
		}
		base = map[string]any{"refUpdateRule": rule, "rules": ref["rules"]}
	}
	var latest any
	for _, review := range p.Reviews {
		if strings.EqualFold(review.Author, e.viewer) && review.State != "PENDING" {
			latest = map[string]any{"state": review.State, "submittedAt": review.SubmittedAt}
		}
	}
	commit := map[string]any{"committedDate": p.CommittedAt}
	if checks {
		var rollup any
		if state := githubRollupState(p); state != "" {
			rollup = map[string]any{"state": state}
		}
		commit["statusCheckRollup"] = rollup
	}
	// comments(last: 10) and reviews(last: 10): the conversation comments
	// and the submitted reviews, oldest first, each with its author.
	comments := []map[string]any{}
	for _, comment := range p.Comments[max(len(p.Comments)-githubListActivityDepth, 0):] {
		comments = append(comments, map[string]any{"author": map[string]any{"login": comment.Author}, "createdAt": comment.CreatedAt})
	}
	reviews := []map[string]any{}
	for _, review := range p.Reviews[max(len(p.Reviews)-githubListActivityDepth, 0):] {
		var submitted any
		if review.State != "PENDING" {
			submitted = review.SubmittedAt
		}
		reviews = append(reviews, map[string]any{"author": map[string]any{"login": review.Author}, "submittedAt": submitted})
	}
	return map[string]any{
		"id":                       p.NodeID,
		"number":                   p.Number,
		"url":                      githubPullURL(r, p),
		"title":                    p.Title,
		"isDraft":                  p.Draft,
		"createdAt":                p.CreatedAt,
		"updatedAt":                p.UpdatedAt,
		"headRefOid":               p.HeadSHA,
		"headRefName":              p.HeadRef,
		"baseRefName":              p.BaseRef,
		"isCrossRepository":        p.HeadRepo != "",
		"author":                   githubActor(p.Author, p.AuthorName),
		"totalCommentsCount":       userNoteCount(p),
		"reviewDecision":           decision,
		"mergeStateStatus":         githubMergeStateStatus(r, p, e.viewer),
		"mergeable":                githubMergeable[p.Mergeable],
		"viewerDidAuthor":          strings.EqualFold(p.Author, e.viewer),
		"reviewRequests":           map[string]any{"nodes": requests},
		"latestOpinionatedReviews": map[string]any{"nodes": opinions},
		"viewerLatestReview":       latest,
		"reviewThreads":            map[string]any{"pageInfo": map[string]any{"hasNextPage": len(threads) > githubGraphQLPageSize}, "nodes": threads[:min(len(threads), githubGraphQLPageSize)]},
		"baseRef":                  base,
		"commits":                  map[string]any{"totalCount": p.Commits, "nodes": []map[string]any{{"commit": commit}}},
		"comments":                 map[string]any{"nodes": comments},
		"reviews":                  map[string]any{"nodes": reviews},
	}
}

// githubListActivityDepth is the depth of PullsSearch's comments and
// reviews connections, which the app's query selects.
const githubListActivityDepth = 10

// githubRollupState is the head commit's StatusState over its checks: a
// failed or cancelled job is FAILURE, a live one PENDING, a check the
// base requires with no job EXPECTED, else SUCCESS; no checks is "".
func githubRollupState(p *Pull) string {
	if p.CI == nil || len(p.CI.Jobs) == 0 {
		if len(p.Readiness.RequiredChecks) > 0 {
			return "EXPECTED"
		}
		return ""
	}
	state := "SUCCESS"
	for _, job := range p.CI.Jobs {
		switch job.Status {
		case "failed", "canceled":
			return "FAILURE"
		case "running", "pending":
			state = "PENDING"
		}
	}
	for _, name := range p.Readiness.RequiredChecks {
		if p.ciJob(name) == nil && state == "SUCCESS" {
			state = "EXPECTED"
		}
	}
	return state
}

// normalizeList validates and fills the fields the project lists read.
func (p *Pull) normalizeList() error {
	for i, login := range p.Reviewers {
		if strings.TrimSpace(login) == "" || slices.ContainsFunc(p.Reviewers[:i], func(other string) bool { return strings.EqualFold(other, login) }) {
			return fmt.Errorf("reviewers[%d]: %q is empty or listed twice", i, login)
		}
	}
	p.CreatedAt = stringsx.FirstNonEmpty(p.CreatedAt, "2026-01-01T00:00:00Z")
	p.UpdatedAt = stringsx.FirstNonEmpty(p.UpdatedAt, p.CreatedAt)
	p.CommittedAt = stringsx.FirstNonEmpty(p.CommittedAt, p.CreatedAt)
	for name, value := range map[string]string{"createdAt": p.CreatedAt, "updatedAt": p.UpdatedAt, "committedAt": p.CommittedAt} {
		if _, err := time.Parse(time.RFC3339, value); err != nil {
			return fmt.Errorf("%s %q is not RFC 3339", name, value)
		}
	}
	switch {
	case p.Commits < 0:
		return errors.New("commits is negative")
	case p.Commits == 0:
		p.Commits = 1
	}
	return nil
}

// githubKeySearch is a ticket Work's search (PullsByKey): a repository's
// pull requests in any state whose title holds a phrase, or whose head
// branch begins with a prefix.
var githubKeySearch = regexp.MustCompile(`^repo:([^\s/]+/[^\s/]+) is:pr (?:in:title "([^"]+)"|head:(\S+))$`)

// ghPullsByKey answers PullsByKey's three parts, each while its want
// variable is set and from its own after cursor, a page of 100:
//
//   - byTitle, the pulls whose title's words (runs of letters and digits,
//     case ignored) hold the phrase's words in order;
//   - byHead, the pulls whose head branch begins with the prefix, case
//     ignored;
//   - repository.refs, the repository's branches (Repo.branchNames) whose
//     name holds key, case ignored;
//
// the pulls in any state, newest first, as GitHub matched them in the
// measurements. A repository not on the host answers GitHub's search
// refusal and a null repository for the parts asked.
func ghPullsByKey(e *Engine, c *call, v graphQLVars) response {
	owner, err1 := v.str("owner")
	name, err2 := v.str("name")
	title, err3 := v.str("title")
	head, err4 := v.str("head")
	key, err5 := v.str("key")
	wantTitle, err6 := v.boolean("wantTitle")
	wantHead, err7 := v.boolean("wantHead")
	wantBranches, err8 := v.boolean("wantBranches")
	titleAfter, err9 := v.cursor("titleAfter")
	headAfter, err10 := v.cursor("headAfter")
	branchesAfter, err11 := v.cursor("branchesAfter")
	if err := firstErr(err1, err2, err3, err4, err5, err6, err7, err8, err9, err10, err11); err != nil {
		return unhandled("PullsByKey: %v", err)
	}
	project := owner + "/" + name
	byTitle, byHead := githubKeySearch.FindStringSubmatch(title), githubKeySearch.FindStringSubmatch(head)
	if byTitle == nil || byTitle[2] == "" || byHead == nil || byHead[3] == "" || byTitle[1] != project || byHead[1] != project {
		return unhandled("PullsByKey queries %q and %q are not a title phrase and a head prefix of %s", title, head, project)
	}
	data := map[string]any{}
	r := e.repoOn("github", c.http.host, project)
	if r == nil {
		var errs []map[string]any
		for _, part := range []struct {
			want    bool
			path    string
			message string
		}{
			{wantTitle, "byTitle", githubSearchNotVisible},
			{wantHead, "byHead", githubSearchNotVisible},
			{wantBranches, "repository", fmt.Sprintf("Could not resolve to a Repository with the name '%s'.", project)},
		} {
			if part.want {
				data[part.path] = nil
				errs = append(errs, map[string]any{"path": []string{part.path}, "message": part.message})
			}
		}
		return jsonResponse(map[string]any{"data": data, "errors": errs})
	}
	search := func(match func(p *Pull) bool, offset int) map[string]any {
		nodes := []map[string]any{}
		for i := len(r.Pulls) - 1; i >= 0; i-- {
			if p := &r.Pulls[i]; match(p) {
				nodes = append(nodes, map[string]any{
					"url": githubPullURL(r, p), "number": p.Number, "title": p.Title, "state": strings.ToUpper(p.State),
					"isDraft": p.Draft, "headRefName": p.HeadRef, "author": githubActor(p.Author, p.AuthorName),
				})
			}
		}
		return graphQLConnection(nodes, offset, githubGraphQLPageSize)
	}
	if wantTitle {
		phrase := searchWords(byTitle[2])
		data["byTitle"] = search(func(p *Pull) bool { return containsWords(searchWords(p.Title), phrase) }, titleAfter)
	}
	if wantHead {
		prefix := strings.ToLower(byHead[3])
		data["byHead"] = search(func(p *Pull) bool { return strings.HasPrefix(strings.ToLower(p.HeadRef), prefix) }, headAfter)
	}
	if wantBranches {
		refs := []map[string]any{}
		for _, branch := range r.branchNames() {
			if strings.Contains(strings.ToLower(branch), strings.ToLower(key)) {
				refs = append(refs, map[string]any{"name": branch})
			}
		}
		data["repository"] = map[string]any{"refs": graphQLConnection(refs, branchesAfter, githubGraphQLPageSize)}
	}
	return graphQLData(data)
}

// searchWords is text's runs of ASCII letters and digits, lower case.
func searchWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}

// containsWords reports whether words holds phrase's words in order, next
// to one another.
func containsWords(words, phrase []string) bool {
	if len(phrase) == 0 {
		return false
	}
	for i := 0; i+len(phrase) <= len(words); i++ {
		if slices.Equal(words[i:i+len(phrase)], phrase) {
			return true
		}
	}
	return false
}
