# Fake forge

`forgefake` answers the `gh pr create`, `glab mr create` and repository
`ssh -G` invocations an isolated boot makes, and the requests of its forge
API transport (every other GitHub and GitLab call), from a fixture a test
seeds. The CLI path is:

1. `internal/git` runs every forge CLI through `Core.runSpec`. Under
   `--harness` and `--soak`, `WithIsolatedForgeCLIs` (`forge_cli.go`)
   executes `cmd/ao-mockforge` in its place and sets `AO_FORGE_CLI` to the
   impersonated name. With no fake configured the call fails before
   anything runs; it never falls through to `PATH`.
2. `ao-mockforge` forwards argv, cwd and stdin to the harness over the
   control channel (`internal/harness/control`, `POST /forge`) and prints
   the answer.
3. `Engine.Handle` routes the call, answers from the seeded fixture and
   records it. `internal/harnessrpc` exposes `HarnessForgeSeed`,
   `HarnessForgeInvocations`, `HarnessForgeOffline`,
   `HarnessForgeRateLimit`, `HarnessForgeRefuse`, `HarnessForgeRelease`,
   `HarnessForgeAdvanceJob`, `HarnessForgeOrigin` and the `harness:forge` event. `HarnessReset`
   clears the fixture, the log, the offline state, the rate limits and the
   refusals, and releases every held answer.

The HTTP path: `harnessrpc.StartForgeAPI` serves `Engine.ServeHTTP` on its
own loopback listener and hands its base URL and fixed token to the boot
(`app.SetForgeAPI`), whose `forgeapi.Service` is built with
`Options.Isolated` (see
[forge transport](../../../docs/architecture/forge-transport.md#isolation)).
`ServeHTTP` maps a REST request onto the `api` route it stands for
(`http.go`) and a GraphQL request onto the operation its `operationName`
names (`github_graphql.go`; GitLab's in `gitlab_lists.go`), and answers
from the same fixture. A GitLab REST write whose `Content-Type` is not
`application/json` is unhandled, since GitLab reads such a body as
something other than JSON (`decodeRESTBody`). Offline drops the
listener's open connections and records each request that arrives as
route `offline`, dropping it without a reply.

The engine lives in the harness process, not the binary, so seeding and
inspection go through the harness wire with no fixture files.

## Answer rules

- A call no route claims, or one carrying a flag, `--json` field, query
  parameter or header its handler does not implement, is unhandled: exit 1
  with the full argv on stderr (CLI), or 404 with the method and path in
  `detail` (HTTP), recorded with `unhandled: true`. So is a GraphQL
  request for an operation the fake does not implement, or whose
  document declares, or whose request supplies, other variables than the
  operation's entry in `githubGraphQL` or `gitlabGraphQL`. A GraphQL
  request the forges' validation refuses (`GraphQLRequestProblems`,
  `graphql_check.go`: a variable used but not declared, declared but not
  used or declared twice, a non-null one without a default missing or
  null, one sent undeclared) is answered as GitHub and GitLab answer it,
  200 with the errors and no data, and recorded as unhandled. The check
  tokenizes the document; it does not check value types, fields,
  arguments or directives, and refuses a document with a fragment or a
  second operation. `cmd/ao-mockforge`'s `TestMain` fails when an
  operation `internal/git` defines never reached a rig. The rigs also
  check each 200 GraphQL answer against the request's document and the
  forge's schema (`internal/git/forgeschema`): a member the document
  does not select under that response name, aliases included, or a
  scalar of the wrong JSON kind fails the test. The engine itself loads
  no schema; the documents are validated where they are defined. An HTTP request with a token
  other than the fixed one is an unhandled 401; one with no token at all
  (the boot's dev-server scan probing its own listeners) is a 401 that is
  not recorded. A request with the fixed token whose connection ends
  before the body it declared arrives (a cancelled call) gets no reply
  and is recorded on route `aborted`, not as unhandled; an offline forge
  and a wrong token read as they do for a whole request. Specs assert no
  unhandled call occurred
  (`e2e/tests/forge-helpers.ts`, `expectEveryForgeCallHandled`).
- A well-formed call for something the fixture lacks (an unknown PR, a
  missing upload) answers the forge's own not-found error: GitHub GraphQL
  answers 200 with a `NOT_FOUND` error beside null data, REST answers 404.
  That is a handled call.
- A GraphQL handler reads its operation's variables, never the query
  text, and answers only the parts the document's `@include` and `@skip`
  variables select. Its nodes carry the shapes the real API returns for
  the app's selections: every connection has `pageInfo`, an absent time
  is `null`, and an actor without a display name has no `name` key.
- A handler implements everything its route admits. Do not add a route
  that accepts a mutation and answers success without changing state. A
  mutation's request body is decoded strictly: a parameter its handler
  does not implement is unhandled. A mutation the forge would refuse
  (a moved head, a blocked merge, a viewer without the role) answers the
  forge's own refusal and changes nothing.
- A refusal (`SetRefusal`, `HarnessForgeRefuse`) makes one route answer
  a given status, headers and JSON body in place of its handler, for
  `times` requests or until cleared (status 0): 401, 403, 404, 405, 409,
  422, 502 or 504 on any route, or 200 with an `errors` body on a GraphQL
  operation, which is how GitHub refuses a mutation (and answers a
  secondary rate limit). The route is a REST route's
  name (`glab api approve`), `gh graphql <operation>` or
  `glab graphql <operation>`. It is answered
  after the route matched and before its handler runs, so nothing
  changes, and is recorded under the route. With `hold` the request is
  recorded at once and answered only on `ReleaseRefusal`
  (`HarnessForgeRelease`, `{route, drop}`), so a spec can act while it is
  in flight; with `drop` the held request is closed with no reply, its
  answer lost. A 401 on a mutation is
  retried once after the transport's token refresh and then probed with
  `GET user`, so drive one with `times` 0.
- `routes.go` is the whole CLI and REST route table, `githubGraphQL` and
  `gitlabGraphQL` the whole GraphQL ones. A route's flag list is closed; a REST route's flags
  are the request properties `httpCall` synthesizes (`hostname`,
  `method`, and `accept` for a GitHub `application/vnd.github.*` media
  type). A request body is read up to 4 MiB; past it the request is
  unhandled.
- A handler answers status and headers through its response (`status`,
  `header`). A route that lists the `if-none-match` flag is conditional:
  its 200s carry an ETag (a hash of the body) and a request naming the
  current one is a bodiless 304 under the same route. Only routes whose
  real endpoints send an ETag the app revalidates list it
  ([measurements](../../../docs/references/forge-api-measurements.md#conditional-requests));
  on any other route `If-None-Match` is an unimplemented flag. `Range` is
  likewise a flag only the two job log routes list, each answering it as
  its forge does (below); on any other route it is unhandled. A log
  (`body`) is written after the engine's lock is released.
- A rate limit (`SetRateLimit`) is per forge and pool: GitHub `core`
  (REST) and `graphql`, GitLab `throttle_authenticated_api`. With
  `remaining` 0 every API request to the pool is answered as the forge
  refuses it (GitHub REST 403, GitHub GraphQL 200 with a `RATE_LIMITED`
  error, GitLab 429 with `Retry-After`), each carrying the quota headers
  and recorded under route `rate limited`; otherwise requests are
  answered as usual with the pool's quota headers (`limit` 5000,
  `remaining` as set, not counting down). The limit lifts in the second
  of its `reset`. Attachments are outside the quota.

## Adding an endpoint

1. Add the fixture field the answer needs to `fixture.go`, with defaults
   and validation in `normalize`.
2. Add one handler in `github.go`, `github_graphql.go` or `gitlab.go` and
   one row in `routes.go` (a `commands` entry, or an `api` route with its
   method, pattern and allowed flags) or in `githubGraphQL` (the
   operation's kind, name and variables).
3. Test the routing and refusal in `engine_test.go`, and drive the app's
   own code against the engine in `cmd/ao-mockforge/binary_test.go`, whose
   rig runs the CLIs through the real binary and the forge API transport
   through the engine's HTTP mounts. The second test is what catches drift
   between the app's request and the handler, and between the handler's
   answer and the document's shape.
4. Update the table below.

## Invocations

Handled, covering the reads the review pane, the Pull requests page, git
status and CI make, the thread resolve toggle and the Create PR/MR
dialog. Every row but the CLI ones is served over HTTP only: GitHub REST at `/github/rest/E`, GraphQL at
`/github/graphql` (a POST of `{"query", "operationName", "variables"}`),
an attachment URL at `/github/absolute/<host>/<path>`, GitLab REST at
`/gitlab/api/v4/E`, GitLab GraphQL at `/gitlab/api/graphql` (recorded as
`glab graphql <operation>`). The request's Host header is the invocation's
recorded `host` (an attachment's is the host in its path); a GraphQL
invocation also records its `operation` and `variables`, and a REST
write its JSON `body` (at most 64 KiB), so a spec can assert what the
fake received. P is the
project's path, escaped as one segment (`grp%2Fsub%2Ftool`).

| Forge | Invocation (route) | App caller |
|---|---|---|
| GitHub | `GET repos/O/R` (`gh repository identity`) | repository identity; ReadPipeline's CI permission (`permissions` from the repository's `merge.permission`) |
| GitHub | `GET repositories/ID` (`gh repository by id`) | a clone by verified identity: `id`, `full_name` and `name` of the repository seeded on the asked host with that id |
| GitLab | `GET projects/P` (`glab repository identity`, conditional) | repository identity, and by numeric id the read a clone by verified identity makes; the merge settings the Merge section reads, and `permissions.project_access` from `merge.permission` (null with `merge.sharedAccess`, a role through a group share); `forked_from_project` (id, path) for a repository whose `parent` is seeded |
| GitLab | GraphQL `ProjectAccess(fullPath)` | `project.maxAccessLevel.integerValue` from `merge.permission`, however granted; a project not on the host is a null `project` |
| ssh | `-G -o CanonicalizeHostname=no -o PermitLocalCommand=no [-l U] H` | local SSH host resolution, from fixture `sshHosts` |
| GitHub | `gh pr create --title T --body B [--base B] [--draft]` | GitCreatePR |
| GitLab | `glab mr create --title T --description D --yes --no-editor [--target-branch B] [--draft]` | GitCreatePR |
| GitHub | GraphQL `PRTick`, `PRTickWithoutCanAssign(owner, name, number, wantDetail, wantThreads, wantEvents, wantChecks, wantReactions, pageSize, wantManage, wantTeams, wantCheckRuns, wantWorkflowRuns)` (`gh graphql PRTick`, `gh graphql PRTickWithoutCanAssign`) | ReadPR: detail and viewer with the repository's merge settings and the merge box (readiness, opinions, thread states, base protection, auto-merge) and, while `wantManage`, the management fields (`PRTickWithoutCanAssign` omits `viewerCanAssign` for GHES 3.20-3.22), the first `pageSize` threads and comments (each comment's `reactionGroups` only while `wantReactions`), the newest 100 timeline items, head commit rollup (CI, each check's `isRequired`); a check run answers its `__typename` alone without `wantCheckRuns` and no `checkSuite` without `wantWorkflowRuns`, a team reviewer its `__typename` alone without `wantTeams`; `teamsRefused` refuses a read selecting teams with no `data` beside an `INSUFFICIENT_SCOPES` error naming `combinedSlug`, and `tokenCannotRead` (`checks`, `actions`) nulls each check run or its `checkSuite.workflowRun` beside a FORBIDDEN error at its path; `viewerPermission` on every read |
| GitHub | GraphQL `PRThreadsPage`, `PRCommentsPage(owner, name, number, after, wantReactions, pageSize)`, `PRThreadStatesPage(owner, name, number, after)` | ReadPR: review threads and comments past the first page, `pageSize` per page (a thread's first comments too), and thread states past the first 100 |
| GitHub | GraphQL `PRTimelinePage(owner, name, number, before, wantTeams)` | ReadPR events: older timeline pages, read backwards, with team reviewers and `teamsRefused` as PRTick |
| GitHub | GraphQL `ThreadCommentsPage(threadID, after, wantReactions)`, `RollupContextsPage(commitID, number, after, wantCheckRuns, wantWorkflowRuns)` | ReadPR: one thread's comments, the rollup's contexts past 100 with the parts and `tokenCannotRead` as PRTick |
| GitHub | GraphQL `PRMergeTarget(owner, name, number)`, `ViewerApproval(owner, name, number)` | merge actions: the pull's node id and head, `isMergeQueueEnabled` and `isInMergeQueue`; Unapprove: the viewer's standing approval |
| GitHub | GraphQL `ViewerReviews(owner, name, number)` | SubmitReview, before its POST and to settle a lost answer: the pull's newest 100 reviews with `fullDatabaseId`, `viewerDidAuthor`, `state`, `body` and `commit.oid` |
| GitHub | GraphQL `MergePR`, `EnableAutoMerge(pullRequestID, method, expectedHeadOid)` | Merge now (merged, MergedEvent and ClosedEvent, head deleted when the repository does) and Auto-merge (armed, the method's enabled event); a head other than `expectedHeadOid` answers "Head branch was modified. Review and try the merge again."; on a `merge.mergeQueue` base a merge answers GitHub's "Changes must be made through the merge queue" rule violation and an auto-merge with a method is refused |
| GitHub | GraphQL `EnqueuePR(pullRequestID, expectedHeadOid)`, `DequeuePR(pullRequestID)`, `EnableQueuedAutoMerge(pullRequestID, expectedHeadOid)` | the merge queue (`merge.mergeQueue`, a pull's `queued`; see `merge_queue.go`): join now (a pull that could merge now takes the next position), leave, and join when ready (auto-merge with no method, which queues a pull that could merge now at once); each refuses an unqueued base, a viewer below WRITE, and a moved head where it names one. PRTick answers `isMergeQueueEnabled`, `isInMergeQueue`, `mergeQueueEntry` and the base's `mergeQueue.entries.totalCount` |
| GitHub | GraphQL `DisableAutoMerge`, `MarkPRReady(pullRequestID)`, `UpdatePRBranch(pullRequestID, expectedHeadOid)`, `DismissReview(reviewID, message)` | Cancel auto-merge, Mark ready, Update branch (the head moves to a new commit; `FORBIDDEN` unless the viewer may update it, `viewer.updateBranch`, which a fork's pull without `maintainerCanModify` allows its author alone, answered as `viewerCanUpdateBranch` while behind), Unapprove (the review reads DISMISSED, a ReviewDismissedEvent) |
| GitHub | `POST repos/O/R/pulls/N/reviews` with `{event, body?, commit_id?, comments?}` (`gh api pull reviews`) | Approve and SubmitReview: the viewer's review, a timeline item, and a thread of the viewer's per line comment (`{path, body, line, side, start_line?, start_side?}`, its line not checked against the diff); the author's approval and a comment without a side are GitHub's 422 |
| GitHub | `POST repos/O/R/pulls/N/comments` with `{body, commit_id, path, line?, side?, start_line?, start_side?, subject_type?}` (`gh api pull comments`) | PostPRLineComment: a thread of the viewer's on a line, a range (one side) or a file (`subject_type: "file"`); a `commit_id` other than the head is a 422 (the fake models no older commit) |
| GitHub | `POST repos/O/R/pulls/N/comments/ID/replies`, `POST repos/O/R/issues/N/comments` with `{body}` (`gh api pull comment reply`, `gh api issue comments`) | ReplyToPRThread and SubmitReview's held replies (404 unless ID is a thread's first comment, 403 when `viewer.reply` is false, answered as `viewerCanReply`), PostPRComment (a conversation comment) |
| GitHub | GraphQL `CommentOwner(id)` | EditPRComment and DeletePRComment: the comment's type and the pull request and repository it is on; an id no repository on the host has is a `NOT_FOUND` |
| GitHub | GraphQL `UpdateReviewComment`, `UpdateIssueComment(id, body)`, `DeleteReviewComment`, `DeleteIssueComment(id)` | EditPRComment and DeletePRComment by node id (`PRRC_ao<id>`, `IC_ao<id>`): the author or a WRITE, MAINTAIN or ADMIN viewer may edit (sets `editedAt`) and delete, else `FORBIDDEN`; a thread whose only comment goes is deleted with it |
| GitHub | `DELETE repos/O/R/git/refs/heads/B` (`gh api delete branch`) | the head branch delete after a merge: 204, then 422 "Reference does not exist" |
| GitHub | GraphQL `ThreadOwner(id)`, `SetThreadResolved(threadID, resolved)` | SetThreadResolved: the thread's type and the pull request and repository it is on (an id no repository on the host has is a `NOT_FOUND`), then the flip of the seeded thread (`FORBIDDEN` unless the viewer may resolve, `viewer.resolve`: WRITE or the author, answered as each thread's `viewerCanResolve` and `viewerCanUnresolve`) |
| GitHub | GraphQL `PullsSearch(query, after, wantChecks)` | project PR list: `search` over `is:pr is:open repo:O/R` (any other query is unhandled), the repository's open pulls newest first in pages of 100 with their `issueCount`, beside the viewer, each with its last 10 `comments` and submitted `reviews`, its opinionated reviews (state, `viewerDidAuthor`), the first 100 review threads' `isResolved` with `pageInfo`, the base's `refUpdateRule` (its `requiredApprovingReviewCount` alone) and `rules` as PRTick answers them, and its head's rollup `state` while `wantChecks` (null beside a FORBIDDEN error per row when `tokenCannotRead` has `checks`); a repository not on the host answers GitHub's search refusal (null `search` beside an error) |
| GitHub | GraphQL `PRsByHead(owner, name, head, states, after)` | PR lookup by branch (checkout origin and, for a fork, its `parent`) in the given `states` (`OPEN`, `CLOSED`, `MERGED`): the repository's node id and `parent`, pages of 100 with each PR's node id, `baseRefName`, `isDraft`, `headRefName`, `author`, `isCrossRepository` (a pull with `headRepo`) and `headRepository { id }` (the seeded fork `headRepo` names, else a generated id) |
| GitHub | GraphQL `PullsByKey(owner, name, title, head, key, want*, *After)` | Work's key search, each part while its `want` variable is set and from its own cursor, a page of 100: `byTitle` (`repo:O/R is:pr in:title "KEY"`, the title's words in order, ignoring case), `byHead` (`repo:O/R is:pr head:KEY`, a branch-name prefix, ignoring case), each pull in any state, newest first, and `repository.refs(refPrefix: "refs/heads/", query: KEY)` (the branch names holding the key, ignoring case); any other query is unhandled; a repository not on the host answers GitHub's search refusal and a null repository for the parts asked |
| GitHub | GraphQL `PullHistory(owner, name, after)`, `PullHistoryMore(owner, name, number, wantReviews, reviewsBefore, wantApprovals, approvalsAfter, wantComments, commentsBefore)` | pull request history: the repository's pulls by `updatedAt`, newest first (a tie newest in fixture order first), 50 a page beside the repository's node id and `parent`, each with its state, `isDraft`, head branch and `headRepository { id }`, times (`mergedAt` for a merged pull, `closedAt` for one not open), its newest 50 `COMMENTED` and `CHANGES_REQUESTED` `reviews` and conversation `comments` (`last`, `pageInfo` backward), and its first 3 `APPROVED` reviews as `approvals`, each with `comments { totalCount }`, the thread comments seeded with its id (`review`), each author with `__typename` (`Bot` for one seeded with no display name); then one pull's acts of each kind its `want` variable names, 100 a page, reviews and comments before their cursor (the newest without one), approvals after theirs; another pull number is a `NOT_FOUND` |
| GitHub | GraphQL `PRStates(ids)` | merged-PR cleanup: state and `mergedAt` of tracked PRs by node id; an unknown id is a `NOT_FOUND` error at its `nodes` index |
| GitHub | GraphQL `MergedPRs(owner, name, first, after)` | merged heads (checkout origin and its `parent`), in fixture order, with the repository's id and `parent` and each head's `headRepository { id }` |
| GitHub | `GET repos/O/R/actions/runs?[per_page=N][&page=N][&branch=B][&status=S]` (`gh api runs`, conditional) | pipelines list: every run of the repository, highest id first, `status` a run status or conclusion; `Link` rel="next" while more pages exist |
| GitHub | `GET repos/O/R/actions/runs/ID` (`gh api run`, conditional) | ReadPipeline: one run |
| GitHub | `GET repos/O/R/actions/runs/ID/jobs?per_page=N[&page=N]` (`gh api run jobs`, conditional) | CI steps of a followed job's run, ReadPipeline's jobs; `Link` rel="next" while more pages exist |
| GitHub | `GET repos/O/R/actions/jobs/ID/logs` (`gh api job logs`, conditional) | CI job log (the current `log` of a started job; 404 while the job is pending and while it sets `logWithheld`, as the real endpoint does until the job's log blob exists, which for a running job is its whole run; a running job with a log models the jobs API still reporting a completed job running); answered directly where the real endpoint redirects to its log blob, with the blob's ETag and Range behavior: a start or closed range is a 206 with `Content-Range`, a suffix range is ignored (200, whole body), a start at or past the end is a 416 (HTTP range semantics; not measured on the forges) |
| GitHub | `POST repos/O/R/actions/jobs/ID/rerun` (`gh api job rerun`) | retry a job: 201, the job replaced by a pending attempt under a new id; 403 while its run is live, for a viewer below write, or "created over a month ago" for a run created more than 30 days ago |
| GitHub | `POST repos/O/R/actions/runs/ID/rerun-failed-jobs` (`gh api run rerun failed`) | retry the failed jobs: 201, each failed or canceled job replaced; 403 while the run is live, when it has none, or for a run created more than 30 days ago |
| GitHub | `POST repos/O/R/actions/runs/ID/cancel` (`gh api run cancel`) | cancel a run: 202, its live jobs canceled; 409 once it completed |
| GitHub | `GET repos/O/R/actions/runs/ID/artifacts?[per_page=N][&page=N]` (`gh api run artifacts`) | the CI read's artifacts flag, ListCIArtifacts: the run's `artifacts`, expired ones included, each with its `expires_at`; `Link` rel="next" while more pages exist |
| GitHub | `GET repos/O/R/actions/artifacts/ID/zip` (`gh api artifact zip`) | artifact download, answered directly where the real endpoint redirects to its blob; 410 once `expired` |
| GitHub | `GET <attachment URL>` (`gh api attachment`) | forge attachments |
| GitLab | `GET projects/P/merge_requests/N` (`glab api merge request`, conditional) | ReadPR, once per read: detail, head SHA for threads, head pipeline for CI, the merge fields with `detailed_merge_status` derived from the fixture |
| GitLab | `GET projects/P/merge_requests/N/approvals` (`glab api approvals`) | ReadPR detail: approvals required and left, the viewer's standing, `require_password_to_approve` from `merge.approvalPassword` |
| GitLab | GraphQL `PullsReviewing`, `PullsAuthored(fullPath, viewer, after)` | project PR list: the open merge requests `viewer` reviews or authored, newest update first in pages of 100, each with its reviewers' `reviewState`, `approvedBy` and `headPipeline.status`; a project not on the host is a null `project` |
| GitLab | GraphQL `PullsReviewingActivity`, `PullsAuthoredActivity(fullPath, viewer, after)` | project PR list: the same merge requests with resolvable and resolved discussion counts and the head commit's `committedDate` |
| GitLab | GraphQL `PullsReviewingApprovals`, `PullsAuthoredApprovals(fullPath, viewer, after)` | project PR list: the same merge requests' `approvalState.rules`, one `ANY_APPROVER` rule requiring the pull's `readiness.requiredApprovals` |
| GitLab | `GET users/ID/events?per_page=N[&page=N][&after=YYYY-MM-DD][&action=commented\|approved]` (`glab api user events`) | project PR list: the viewer's (id 1) `commented on` notes on merge requests (target type `Note` for a conversation comment, `DiffNote` for a thread comment) and `approved` events across the host's projects, newest first, created after the date, `action` keeping one kind as GitLab filters it; another id is a 404, another action unhandled; `X-Next-Page` while more pages exist, a repository's `eventsHidden` events dropped from a page after it is selected |
| GitLab | `GET projects/P/merge_requests/N/discussions?per_page=N[&page=N]` (`glab api discussions`) | ReadPR threads and, from the system notes, events; `X-Next-Page` while more pages exist |
| GitLab | `POST .../approve` with `{sha}`, `POST .../unapprove` (`glab api approve`, `glab api unapprove`) | Approve (409 on a moved head, 401 for a viewer GitLab takes no approval from, and on a `merge.approvalPassword` project) and Unapprove (404 with none), each with its system note |
| GitLab | `PUT .../merge` with `{sha, squash, should_remove_source_branch, auto_merge, merge_when_pipeline_succeeds}` (`glab api merge`) | Merge now (405 while blocked, 401 without the role, 409 on a moved head) and Auto-merge (`auto_merge` or its deprecated `merge_when_pipeline_succeeds`: arms a blocked merge request, with its system note) |
| GitLab | `POST .../draft_notes` with `{note, position?, in_reply_to_discussion_id?, resolve_discussion?}`, `GET .../draft_notes`, `DELETE .../draft_notes/ID`, `POST .../draft_notes/bulk_publish` with `{reviewer_state?}` (`glab api create draft note`, `glab api list draft notes`, `glab api delete draft note`, `glab api publish draft notes`) | SubmitReview: a viewer's draft (a summary, positioned on a line, a range or a file as a discussion's position is, or `in_reply_to_discussion_id` naming a discussion with `resolve_discussion`, else GitLab's 400) answers its id; the list is the viewer's pending drafts in one page (what a submit checks before its first write, and how a publish whose answer was lost is settled); a delete removes the viewer's draft with that id (404 otherwise); publish makes each of the viewer's pending drafts, seeded `draftNotes` included, a thread, a conversation comment or a note of the discussion it replies to (which `resolve_discussion` resolves and its absence reopens; a reply whose discussion went is dropped and the publish still succeeds, as on GitLab), and leaves another author's pending; from 19.3 its `reviewer_state` (`requested_changes`, `reviewed`) then sets a reviewing viewer's state, `requested_changes` reading `reviewed` on a repository with `noChangeRequests`, and before 19.3 the field is unhandled |
| GitLab | `GET projects/P/merge_requests/N/diffs?per_page=N[&page=N]` (`glab api merge request diffs`) | PostPRLineComment and SubmitReview: the pull's `diff` by file (`old_path`, `new_path`, the hunks, `new_file`, `renamed_file`, `deleted_file`); `X-Next-Page` while more pages exist |
| GitLab | `POST .../discussions` with `{body, position?}`, `POST .../notes` with `{body}` (`glab api create discussion`, `glab api create note`) | A discussion without a position is a general thread (a resolvable `DiscussionNote` on no file; SubmitReview's changes-requested thread). PostPRLineComment (a position whose shas are not the merge request's, or whose file, by both paths, or line the pull's `diff` lacks, is a 400; a `line_range` point whose `line_code` is not sha1 of the new path and the diff's two cursors at its line, or whose `type` is not GitLab's, is unhandled; a range may start on the other half, a removed line through an unchanged one, and reads back with its `line_range` as posted), PostPRComment |
| GitLab | `GET .../discussions/D` (`glab api discussion`) | a held reply's draft refused with a 400: one discussion, 404 when gone |
| GitLab | `POST .../discussions/D/notes` with `{body}`, `PUT .../discussions/D/notes/N` with `{body}`, `DELETE .../discussions/D/notes/N` (`glab api create discussion note`, `glab api update discussion note`, `glab api delete discussion note`) | ReplyToPRThread (a thread, or a conversation comment's discussion, whose `replies` it joins; 404 otherwise), EditPRComment and DeletePRComment (the author's, or any as maintainer or owner, else 403); a discussion whose last note goes is deleted, one whose first note goes keeps its id |
| GitLab | `POST .../cancel_auto_merge`, `POST .../cancel_merge_when_pipeline_succeeds`, `PUT .../rebase` | Cancel auto-merge: the first from 19.5 (409 with none armed; a host before 19.5 answers 404), the second on every release (201 with a status hash, `error` with none armed; 401 for a viewer who cannot merge), each taking a car off its train; Update branch (202, the head moves) |
| GitLab | `POST projects/P/merge_trains/merge_requests/N` with `{sha, squash, auto_merge}`, `GET projects/P/merge_trains/merge_requests/N`, `GET projects/P/merge_trains[?scope&sort&per_page&page]` (`glab api add to merge train`, `glab api merge train car`, `glab api merge trains`) | a `merge.mergeTrains` project's train (403 without it): join directly when mergeable and the pipeline finished (201) or with `auto_merge` once the checks pass (202), 400 "Failed to merge" when the strategy is not available, 409 when armed or the head moved, 401 below developer, each answering the target branch's train with GitLab's system note; the car (404 when on no train); every train's active cars by car id, `desc` by default, `X-Total`. Cars stay `idle`: the fake runs no train pipeline. A PUT merge with `auto_merge` on such a project schedules the train add, the preferred strategy there |
| GitLab | `PUT projects/P/merge_requests/N` with any of `{title, description, state_event}` (`glab api update merge request`) | edit (a title's draft prefix sets the draft state), close and reopen (`close`, `reopen`, with their state events, a reopen recorded as `opened`); 403 for a viewer who may not update, 400 for an empty title and for an update naming nothing (`{}` or `null`), as GitLab answers |
| GitHub, GitLab | `GET user` (`gh api user`, `glab api user`) | the fixture's viewer (GitLab's with account id 1): GitLab's detail and project list reads (once per host per 10 minutes), and the transport's probe after a 401 on a mutation on both forges |
| GitLab | `GET projects/P/merge_requests?state=opened\|merged\|all&...` (`glab api merge request list`, conditional) | MR lookup by branch, merged heads (checkout origin), project MR list, Work's key search (`search` with `in=title`, a case-insensitive substring of the title); the full view, with `project_id` and `source_project_id` (a pull with `headRepo` answers its fork's id: the seeded fork's, else a generated one) and the list fields (author, reviewers, draft, times, `user_notes_count`, conflicts, blocking discussions, `detailed_merge_status`), no pipeline; `X-Total` beside `X-Next-Page` |
| GitLab | `GET projects/P/merge_requests?state=all&order_by=updated_at&sort=asc\|desc[&updated_after=T][&updated_before=T]&per_page=100` (`glab api merge request list`, conditional) | pull request history: the merge requests by `updated_at` either way (a tie newest in fixture order first, reversed for `asc`), each bound inclusive; `sort=asc` without `order_by=updated_at` is unhandled |
| GitLab | `GET projects/P/events?action=approved\|commented[&after=D\|&before=D][&sort=asc\|desc]&per_page=N[&page=N]` (`glab api project events`) | pull request history: each `APPROVED` review as an `approved` event on its merge request, and each conversation comment, reply and thread comment as a `commented on` event with its note (`noteable_type` `MergeRequest`, `noteable_iid`, `system` false), each with its review's or comment's id and its author, created after the day `after` names or before the first instant of `before`, by id (not by time) lowest or highest first (`sort=asc` or `desc`), `X-Next-Page` while more pages exist; another action, and `target_type`, is unhandled |
| GitLab | `GET projects/P/merge_requests?iids[]=N...&state=all&per_page=100` (`glab api merge request list`) | merged-PR cleanup: state and `merged_at` of tracked MRs |
| GitLab | `GET projects/P/repository/branches?search=KEY&per_page=100` (`glab api branch list`) | Work's key search: the branch names holding the key, ignoring case, paged with `X-Next-Page`; `^` and `$` anchors are unhandled |
| GitLab | `GET projects/P/pipelines?[per_page=N][&page=N][&ref=R][&status=S][&scope=tags\|branches]` (`glab api pipelines`) | pipelines list: every pipeline of the project, highest id first; a scope answers each tag's latest tag pipeline or each branch's latest branch pipeline (a branch may share a tag's name), then the ref and status filters apply; `X-Next-Page` while more pages exist |
| GitLab | `GET projects/P/pipelines/ID` (`glab api pipeline`) | ReadPipeline: one pipeline; ListPipelines: its `tag` flag, for a pipeline on a tag's name outside the tag scope |
| GitLab | GraphQL `PipelineJobs(fullPath, id, after)` (`glab graphql PipelineJobs`) | ReadPR CI, ReadPipeline's rows: the pipeline's stages in fixture order and its current rows (no retried job) newest first in pages of 100, with the CI action fields (`retryable`, `cancelable`, `playable`, `canPlayJob`, `userPermissions` from the viewer's role and the project's `cancelRole`, the archive), each a build, a bridge or an external commit status by its `kind` (gid, `webPath`, `detailsPath`, `downstreamPipeline` as gitlab.com answers them); a project not on the host is a null `project`, a pipeline it lacks a null `pipeline` |
| GitLab | `GET projects/P/jobs/ID/trace` (`glab api job trace`, conditional) | CI job log (the current `log` of a started job, running included; 404 while the job sets `logWithheld`). A completed job's trace honors a start or closed range (206) and refuses a suffix range (400); a running job's trace ignores `Range` (200, whole body) and a running `synthetic` trace grows on every request |
| GitLab | `POST projects/P/jobs/ID/retry` (`glab api job retry`) | retry a job: 201 with the new pending job; 403 "Job is not retryable" for a live, replaced or non-build job |
| GitLab | `POST projects/P/jobs/ID/cancel`, `POST projects/P/jobs/ID/play` (`glab api job cancel`, `glab api job play`) | cancel a live job (201; a finished one is unchanged; 403 below the project's `cancelRole`), run a manual job (200, pending; 400 "Unplayable Job" otherwise) |
| GitLab | `POST projects/P/pipelines/ID/retry`, `POST projects/P/pipelines/ID/cancel` (`glab api pipeline retry`, `glab api pipeline cancel`) | retry the pipeline's failed and canceled jobs (201), cancel its live jobs (200; 403 below the project's `cancelRole`) |
| GitLab | `GET projects/P/jobs/ID/artifacts` (`glab api job artifacts`) | artifact download: the job's `artifacts` archive; 404 without one |
| GitLab | `GET projects/P/uploads/SECRET/NAME` (`glab api upload`) | forge attachments |
| GitHub | `POST`, `DELETE repos/O/R/pulls/N/requested_reviewers` with `{reviewers?, team_reviewers?}` (`gh api request reviewers`, `gh api remove reviewers`) | reviewers: each added user or team pending with its ReviewRequestedEvent (a re-request included); 403 below triage unless the viewer authored the pull, 422 for the author, a non-member or an unknown team, changing nothing |
| GitHub | `POST`, `DELETE repos/O/R/issues/N/assignees` with `{assignees}` (`gh api add assignees`, `gh api remove assignees`) | assignees; as GitHub does, a non-member, one past 10 assignees, and any change by a viewer who may not assign, is ignored without an error |
| GitHub | GraphQL `PRAssignees(owner, name, number)` | the pull's assignees, which the app counts against GitHub's 10 before a change |
| GitHub | GraphQL `PREditTarget(owner, name, number)`, `EditPR(pullRequestID, title?, body?)` | edit: the node id and body the precondition compares, then the change |
| GitHub | GraphQL `PRLabelTarget(owner, name, number, ids)`, `AddLabels`, `RemoveLabels(labelableID, labelIDs)` | labels: the repository and pull ids and each id's label with its repository (an unknown id is a `NOT_FOUND` error at its `nodes` index); a label of another repository is GitHub's `NOT_FOUND` |
| GitHub | GraphQL `ClosePR`, `ReopenPR`, `ConvertPRToDraft(pullRequestID)` | close, reopen, convert to draft, each with its timeline event; refused for a viewer who may not close, reopen or update respectively, or a pull already in that state |
| GitHub | GraphQL `SearchAssignable(owner, name, query)`, `SearchTeams(org, query)`, `SearchLabels(owner, name, query)` | pickers: the repository's owner (`__typename`, `login`) and `members`, an `organization`'s `teams`, or `labels`, 20 per page with `hasNextPage`; `teamsRefused` answers the teams search as GitHub does a token without `read:org` (null `data` beside an `INSUFFICIENT_SCOPES` error); a login that is no organization is `NOT_FOUND` |
| GitHub | GraphQL `PRMergeMessage(owner, name, number, method)`, `MergePRMessage`, `EnableAutoMergeMessage` (as `MergePR`, `EnableAutoMerge` with `commitHeadline`, `commitBody`) | the default commit message (the fake's own wording, after GitHub's defaults), and a merge or auto-merge with an edited one |
| GitLab | GraphQL `PRManageChecks(fullPath, iid)` | the Details read: `userPermissions`, reviewers with `reviewState`, assignees, labels with their global ids, and `mergeabilityChecks` (`REQUESTED_CHANGES` FAILED, SUCCESS once overridden, else INACTIVE) |
| GitHub | `GET meta` (`gh api meta`) | the GHES host's release (`installed_version` from `serverVersion`, default `3.23.0`), which the app compares with its 3.20 supported floor |
| GitLab | REST `GET metadata` | the host's release (`serverVersion`), which the app compares with its supported floor |
| GitLab | GraphQL `PRSetReviewers`, `PRSetAssignees(projectPath, iid, usernames, mode)`, `PRSetLabels(projectPath, iid, labelIds, mode)`, `PRSetDraft(projectPath, iid, draft)` | the set mutations, `mode` `APPEND` or `REMOVE`, each answering the merge request's list or draft state, the people mutations with `allowsMultipleReviewers` and `allowsMultipleAssignees`: as GitLab does, a non-member and an unknown label id are skipped without an error (an added reviewer gets its note), and a `merge.free` project keeps only the list's first; denied (null field beside GitLab's permission message) below developer; refused before execution on a server that lacks `operationMode`. The draft mutation moves the title's prefix, with its note |
| GitLab | GraphQL `PRRereview(projectPath, iid, userId)`, `PRBypassChanges(projectPath, iid)` | re-request (the reviewer reads unreviewed, their change request cleared, a note) and bypass (`changesOverridden`, so `detailed_merge_status` leaves `requested_changes`); refused on a server that lacks them, re-request for a viewer who may not update or a user who is no reviewer, bypass below developer |
| GitLab | GraphQL `PRMergeMessage(fullPath, iid)` | the default merge and squash commit messages (GitLab's default templates) |
| GitLab | `GET projects/P/users?search=&per_page=N[&page=N]` (`glab api project users`), GraphQL `SearchProjectLabels(fullPath, search?)` | pickers: `members` matching search with `X-Next-Page` while more pages exist; the project's labels with their global ids, 20 with `hasNextPage` |
| GitLab | `GET projects/P/merge_requests/N/resource_state_events?per_page=N[&page=N]` (`glab api state events`) | ReadPR events: the pull's `stateEvents` (`closed`, `opened` or `reopened` for a reopen, `merged`) |
| GitHub | GraphQL `SuggestionTarget(threadID, commentID)` | ApplyPRSuggestion: the viewer, the thread with its anchor, pull (state, head branch and oid, repository, head repository) and first 100 comment ids, and the comment's body and author (`databaseId` and `name` for a user with a display name) |
| GitHub | GraphQL `SuggestionFile(owner, name, oid, path)` | ApplyPRSuggestion: the tree entry at path on the head commit oid of a pull whose head repository is owner/name (the repository or its `headRepo` fork): `mode` (the mode's value, 33188 for 100644), `type`, `oid` (the blob's SHA-1 id) and the blob's `byteSize` and `isBinary`, from the pull's `files` and `fileModes`; a null `file` for a path the head lacks, a null `object` for another commit |
| GitHub | `GET repos/O/R/git/blobs/SHA` with `Accept: application/vnd.github.raw+json` (`gh api blob`) | ApplyPRSuggestion: the bytes of a file of a pull whose head repository is O/R whose blob id is SHA; 404 otherwise, unhandled without the raw media type |
| GitHub | GraphQL `SuggestionCommit(repository, branch, expectedHeadOid, headline, body?, path, contents)` | ApplyPRSuggestion's `createCommitOnBranch`: the file lands on the head branch, the head moves to a new sha and a thread on a changed line reads outdated; `FORBIDDEN` for a viewer who may not push or a fork head, `UNPROCESSABLE` "Expected branch to point to ..." for another head, `NOT_FOUND` for an unknown branch |
| GitHub | GraphQL `ReactionTarget(id)`, `AddReaction`, `RemoveReaction(subjectID, content)` | SetPRCommentReaction: the comment's type, pull, `viewerCanReact` (`viewer.react`, true by default, which every comment of the pull answers too) and `reactionGroups` (all eight contents); the viewer's reaction added or removed, a repeat changing nothing, `FORBIDDEN` when `viewer.react` is false; an unknown id is `NOT_FOUND` |
| GitLab | `PUT suggestions/ID/apply` (`glab api apply suggestion`) | ApplyPRSuggestion: the note's lines replaced in the pull's `files`, the head moved, the suggestion applied (`appliedSuggestions`); 403 below developer or `viewer.push` false, 400 "A suggestion is not applicable." when not appliable, 404 for an unknown id |
| GitLab | `GET`, `POST`, `DELETE projects/P/merge_requests/N/notes/ID/award_emoji[/AWARD]` (`glab api note award emoji`, `glab api create note award emoji`, `glab api delete note award emoji`) | SetPRCommentReaction: the note's awards paged by `X-Next-Page`; an add answers 201, a duplicate GitLab's 404 "has already been taken", a blank name 400; a delete answers 204, another user's award 403, an unknown one 404; a note not on the merge request 404 |
| GitLab | GraphQL `MRNoteReactions(fullPath, iid, after?)` | ReadPR threads: every note (`gid://gitlab/DiffNote/N`, `Note/N` or `DiscussionNote/N`, system notes included) with its `awardEmoji`, 100 per page |
| GitHub | GraphQL `ForgeFacts8`, `ForgeFacts32`, `ForgeFacts128` (per slot N: `oN`, `nN`, `xN`, `rN`, `uN`) | ResolveFacts: slot `rN` the repository's issue or pull by number (`__typename`, title, state, url; a missing repository or item null beside a `NOT_FOUND` at `["rN"]` or `["rN","issueOrPullRequest"]`), `uN` the host's account by login (`User` or `Organization`, null when none) |
| GitLab | GraphQL `ForgeFacts4`, `ForgeFacts16`, `ForgeFacts32` (per slot N: `pN`, `nN`, `tN`, `sN` and the flags `qN`, `iN`, `mN`, `lN`, `msN`, `snN`, `uN`, `gN`, `eN`) | ResolveFacts: `kN` the project's issue, merge request, label (first by title), milestone (by title, a group one's `webPath` under its group) or snippet (by gid), each part only while its flag is set; `vN` the user by username; `wN` the group by path and its epic (`workItem`, state `OPEN` or `CLOSED`); a missing project, user, group or item is null, a missing label, milestone or snippet no node |
| GitLab | GraphQL `ForgeFactsLabels(p, after)` | ResolveFacts `labels:` key: the project's `labels` by title (no group labels), 100 a page by cursor; a missing project is null |

Unhandled (fail with their request): GitLab's discussion resolve PUT.
A lost or cut-short answer is not
a fake behavior: a test wraps the engine in a handler that runs the route
and then drops or truncates the response.

## Fixture notes

- A request answers only for a repository whose seeded `host` equals its
  Host header as given, port included; a GraphQL node (a thread or commit
  id) resolves only among repositories on that host. Another host answers
  the forge's not-found.
- `gh pr create` and `glab mr create` resolve the repository from the
  call's cwd (`git config remote.origin.url`). The seeded `host` and
  `project` must match that origin. An HTTP request names its project.
- A GitLab path may name the project by its numeric `id` instead of its
  path; both resolve.
- A create opens the pull for the cwd's checked-out branch and commit
  (read with git) into `main` unless the call names a base, numbered one
  past the repo's highest. It does not check that the branch was pushed.
- GitHub's viewer is the fixture's `viewer`, answered on every PRTick that
  wants the detail; a reseed changes it on the next read.
- A pull's merge box is its `readiness` (approvals and checks the base
  requires, conversation resolution, behind, an armed auto-merge, a GitLab
  approval override), its repository's `merge` settings and the viewer's
  role, and its reviews, CI, threads and `mergeable`. Omitted, nothing is
  required and the viewer can write, so an open pull with no conflicts is
  ready on both forges. GitHub's `mergeStateStatus` and GitLab's
  `detailed_merge_status` are derived from them in each forge's order,
  never seeded. A GitLab draft is its title prefix, as on GitLab.
- `events` are the timeline items (GitHub) or system notes (GitLab) a
  pull carries besides its reviews; every action appends its own. A
  GitHub review is its own timeline item. A seeded GitLab approval has no
  note: seed an `approved` event beside it for one. An armed auto-merge
  stays armed until merged or canceled: the fake does not merge it when
  the pull becomes ready, and a merge queue never merges its entries.
- `pipelines` are a repository's pipelines beside its pulls' `ci`; the
  lists answer both, highest id first, and a pipeline id and a job id
  are each unique in their repository (a seed that repeats one is
  refused). A pipeline's `createdAt` defaults to the seed time. A pull's `ci` defaults to a merge request pipeline of its
  head (GitLab ref `refs/merge-requests/N/head`). A pipeline's `refKind`
  is answered as each forge can: GitHub only through the run's event
  (`source`, defaulting to push, release or pull_request by kind), GitLab
  through the merge request ref, the tag scope (each tag's latest tag
  pipeline) and the single pipeline's `tag`.
- `reviewers` are the logins asked for a review (GitHub
  `reviewRequests`, GitLab `reviewers`); a GitHub review from one ends its
  request. `changeRequests` are the GitLab reviewers who requested
  changes (their reviewer state, and `detailed_merge_status`
  `requested_changes`); an approval replaces the viewer's. A GitLab
  reviewer's `reviewState` is `approved` while their approval stands,
  `requested_changes` when in `changeRequests`, `reviewed` once they
  commented (a thread comment or a note), else `unreviewed`; the
  viewer's comments and approvals are also its events feed. `createdAt`,
  `updatedAt`, `committedAt` and `commits` feed the project list rows.
  A GitLab repository's `eventsHidden` makes its viewer events ones
  GitLab no longer shows the viewer: the events feed selects them into a
  page and drops them after, so a page comes back short and still names
  the next, as GitLab's does.
- The management fixture: a repository's `members` (each with its GitLab
  user id, generated when omitted) are whom reviews can be requested from
  and who can be assigned; `teams`, `organization` and `teamsRefused` are
  a GitHub organization's, and a GitHub repository's `tokenCannotRead`
  (`checks`, `actions`) is what the viewer's fine-grained token cannot read; `labels` are the repository's (GitHub ids
  generated: GitHub `LA_ao<n>`, GitLab `gid://gitlab/ProjectLabel/<n>`;
  a name may hold a comma). A pull's `teamReviewers` ("owner/slug"),
  `assignees` and `labels` name them. A pull's `viewer` overrides what the
  viewer may do (`update`, `close`, `reopen`, `label`, `assign`, `triage`,
  `admin`, `push`, `updateBranch`, `resolve`, `reply`, `react`), each its own knob,
  otherwise derived from the role and authorship; a fork's pull answers
  `maintainerCanModify` as seeded. A GitHub thread comment's `review`
  is the review it was submitted in (a review of the pull by the
  comment's author; a review submitted with line comments sets it). A GitLab merge request's `stateEvents` are its
  close, reopen and merge events (a seeded closed or merged one without
  one gets one) and `changesOverridden` a standing bypass. A GitLab
  repository's `serverVersion` is its host's release (`GET metadata`,
  default `19.6.0-ee`), which the app compares with its supported floor
  and with the release of a request it chooses by release (the cancel
  routes; bulk_publish's `reviewer_state` from 19.3).
  `noChangeRequests` is a tier without Request changes.
  `serverLacks` `introspection` makes its host refuse
  any document asking for `__type` or `__schema` ("Field '__type'
  doesn't exist on type 'Query'", route `glab graphql introspection
  refused`).
- Who may edit or delete a comment follows from its `author` and the
  viewer's role: on GitHub the author or WRITE and above edits and
  deletes (answered as `viewerCanUpdate` and `viewerCanDelete`); on
  GitLab, whose notes carry no permission, the author or a maintainer or
  owner edits and deletes. Seed a comment of another author's, with a
  GitHub role below WRITE or GitLab's default role, for one the viewer
  may not edit. A
  comment's `editedAt` is GitHub's `lastEditedAt` and GitLab's
  `updated_at`. A GitLab conversation comment's `replies` are the rest of
  its discussion.
- A GitLab position resolves against the pull's `diff`, a unified `git
  diff` (`diff --git`, `rename from`/`rename to`, `new file mode`,
  `deleted file mode` and hunks); a pull with none takes no positioned
  comment. A thread's `oldPath` is a renamed file's path before the
  change, answered as `old_path`. The e2e `publishPullRequest` seeds a
  GitLab pull's `diff` from the pushed change.
- Suggestions and reactions: a pull's `files` (path to content) are
  its head's files, which the tree entry and blob routes serve and a
  suggestion commit or apply rewrites. A GitHub pull's `fileModes`
  (path to `100644`, `100755`, `120000`, `160000` or `040000`) make a
  path executable, a symbolic link (its `files` entry the target), a
  submodule or a directory (these two with no `files` entry). A commit
  outdates the line threads on the lines it changed and moves those
  wholly below them by its line delta. A commit goes through
  `Options.Commit`: the harness (`internal/harnessrpc/forge_origin.go`)
  writes it as a real commit (the file set on the head, its mode kept,
  the message: GitHub's from the mutation, GitLab's "Apply 1
  suggestion(s) to 1 file(s)" with a `Co-authored-by` trailer for the
  note's author at `<login>@example.com`) to the pull's head repository's
  origin, which the harness created (`HarnessForgeOrigin`,
  `<data root>/forge-origin-*/<project>.git`, which `publishPullRequest`
  pushes to), moving the head branch and the pull's head ref, and the
  pull's new head is that commit; a pull whose head repository has no
  origin the harness created there, or whose origin lacks its head, gets
  a generated sha. A GitLab note's suggestions keep the
  `from_content` they had when written: a commit fixes each note's
  replaced text before it changes the files, and an edit reads it again. A GitLab note's suggestions are derived from
  its body (`internal/mdsuggest`) against its thread's lines in `files`
  (widened by a `-N+M` header), with id note id times 1000 plus the
  block's index, `from_content` from the file, appliable while the pull
  is open, the thread not outdated, the lines inside the file and the
  index not in the comment's `appliedSuggestions`. A comment's
  `reactions` are `{name, user, id?}` in GitLab's award names (GitHub's
  contents map onto the eight shared ones; another name on a GitHub
  comment is refused at seed). A pull's `viewer.push` overrides whether
  the viewer may push to its head, otherwise WRITE and above on a head
  that is no fork (GitHub) or developer and above (GitLab).
- The facts reads answer from a repository's `issues` (number, title,
  `open` or `closed`; on GitHub no number of a pull), `pulls`, `labels`
  (a label's `textColor` defaults as GitLab derives it), `milestones`
  (GitLab; a `group` one is an ancestor group's) and `snippets` (GitLab),
  and from the fixture's `accounts`: a GitHub `user` or `org` or a GitLab
  `user` or `group` login on a host, with its display `name` and a
  group's `epics`.
- Generated ids start at 1,000,000 and stay unique across reseeds and
  resets.
- A GitLab job's `kind` makes it a `bridge` (its `downstream` pipeline
  path, none until set) or an `external` commit status (its `targetUrl`,
  stage `external` by default) instead of a build; neither has a log, and
  its trace is the forge's 404. A GitHub run holds builds only.
- A job's `status` may be `manual` on GitLab (a job waiting to be
  played). A retry, on both forges, marks the job `retried` and appends a
  pending attempt of it under a new id; the reads answer only the jobs no
  retry replaced. Every CI action refuses a viewer below write (GitHub)
  or developer (GitLab) with the forge's 403; the refusal messages are
  the fake's. A GitLab project's `merge.cancelRole` (developer by
  default, maintainer or no_one) gates cancel alone, so `cancelBuild` and
  `updateBuild` can differ. GitHub refuses a re-run of a run created more
  than 30 days ago. `artifacts` are a GitHub run's (`pipeline.artifacts`,
  each named, `expired` and `expiresAt` optional) or a GitLab build's
  archive (`job.artifacts`), each `text` or `base64`; the other forge's
  form is refused at seed.
  `AdvanceJob` (`HarnessForgeAdvanceJob`) moves a current job to a later
  status, starting and completing it as its runner would, and the
  pipeline's status follows its current jobs.
- A job's `log` is served as the forge would serve it, and the app's log
  view splits it into rows from what it carries. A GitHub log splits by
  its steps: give each line its own time prefix
  (`2026-01-01T00:00:04.0000000Z text`) and each started step its
  `startedAt`, or the lines stay in one row for the job. A GitLab log is
  the raw trace: write section markers as the runner does
  (`section_start:<unix>:<name>\r\x1b[0K<header>`), and the app's trace
  cleaner turns them into sections.
- A job's `synthetic` log (`SyntheticLog`, `synthetic.go`) is generated
  line by line on each request instead of stored, so a spec can serve a
  log of many megabytes: sections of a fixed number of fixed-width lines,
  each GitHub section stamped with the time of the job's matching started
  step and opened by its `##[group]<name>` line, each GitLab section
  wrapped in the runner's markers. A running GitLab job serves
  `runningLines` lines on its first trace request and `growLines` more on
  each later one (`HarnessReset` restarts the count); a completed job
  serves all of it. Its ETag names the spec and the extent served.

Run `go test ./internal/harness/forgefake ./cmd/ao-mockforge` after a
change here, and the Playwright specs that seed a forge
(`rg -l seedForge e2e/tests`).
