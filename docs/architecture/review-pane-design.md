# Review Pane Design

Unified, virtualized diff/review surface replacing the RHS sidebar system.
It covers local agent diffs (turn / session / workspace / vs-branch) and full
PR/MR review (GitHub and GitLab through their APIs with the token of the
`gh` or `glab` login) without leaving the app.

Status: designed 2026-07-05; all phases shipped (historical spec:
details below reflect the design as written, not the current code).
Superseded in part 2026-07-19: the checkpoint-backed **Turn**/**Session**
scopes were removed with the git-checkpoint machinery; the shipped
scopes are Workspace / Branch / PR, with a per-commit selector on the
branch and PR scopes (`app_review_diffs.go`, `internal/gitdiff/`); the PR
scope also reads a contiguous run of its commits (`OpenPRCommitDiff`).
Superseded in part 2026-08-08: PR polling is keyed by PR, not by
subscription. One refcounted pump per PR key (`PRReference.Key`:
`forge:namespace/repo:number` on the forge's public host,
`forge@host:namespace/repo:number` elsewhere) on both sides of the wire,
with `pr:updated` addressed by that key. See
`frontend/src/lib/components/review/AGENTS.md` → "PR state is keyed by
the PR, not by the pane".
Superseded in part 2026-09-27: standalone PR review (`pr://` threads
started from a PR URL) and the forge CLI patch (`gh pr diff` /
`glab mr diff`) were removed. The PR scope needs a local clone whose
branch has the PR. Every PR read (diff, commit run, commit list, merge conflicts) runs
at the revision of the pane's PR snapshot, the head and the base commit
the forge recorded (`git.PRRevision`), and fetches from origin only the
commits the clone lacks (`Core.EnsurePRObjects`). The recorded base does
not follow the base branch (GitLab's `start_sha` is usually the merge
base), so the conflict read merges the head with the base branch's tip,
read from origin on every read and fetched when the clone lacks it
(`Core.RemoteBranchTip`); a failed read
is the view's error, never "no conflicts". Every PR read takes
`userInitiated`. A read a person asked for (opening the pane or the
conflict view, picking a scope, a commit or hide-whitespace, Reload or
Retry) may ask for git credentials, and its failure has the PR's poll pump
emit its next successful poll even when nothing changed. A read the app
starts (a pump frame, a conflict reconcile, a retry, a pane restored with
its layout) runs with prompts disabled, shows its failure in the pane, and
arms nothing. The review store's entry points default to the unattended
read. So a failed user read is retried once, unattended, on the pump's
next frame; after that only a forge change, a reopen or the user's Reload
or Retry reads again. A failed refresh keeps the diff on screen under its
error. Diffs of every scope are read in chunks with no
size limit, and the frontend holds patch text within a memory budget
([review diff streaming](review-diff-streaming.md)), replacing the
constraint below that full patch text is parsed and held.
Extended 2026-10-20: merge readiness, approve and merge live in a Merge
section of the overview row, forge events join the Conversation feed, and
the pane also opens from a Pull requests page with no thread
([pull requests](../specs/pull-requests.md)).
Extended 2026-11-13: the PR scope's commit picker picks a run of commits,
a run that ends at the head comments in the PR's own home on the lines the
whole PR changes, binary files show their images or sizes, and a line's
gutter menu copies its link
([pull requests](../specs/pull-requests.md#reading-the-diff)).

## Goal

Review any diff (an agent's turn, the whole workspace, a branch against its
base, or a live PR/MR) in one GitHub-style surface (file tree + continuous
virtualized diff + inline comments), with comments batchable to either the
linked agent or the PR itself.

## Approach

Panes get kinds and resizable splits; the review surface is a pane kind,
usually linked to a thread. The diff document is virtualized by the existing
`utils/virtual/` engine, extended with three first-class features
(mid-splice compensation, exact-height rows, group/range queries) and driven
by a new `ReviewVirtualizer` adapter. PR data flows through the existing
`internal/git` forge layer (the forge API transport for GitHub and
GitLab), extended with review-thread read/write APIs and per-PR-key
polling.

## Success Criteria

- [ ] Panes are user-resizable with persisted splits; `plan` opens as a pane;
      the RHS sidebar system is deleted.
- [ ] A 5k-line, 100-file diff scrolls smoothly (no long frames from mount
      storms) with tree navigation, sticky file headers, and stacked/split
      modes.
- [ ] All four local scopes work: Turn, Session, Workspace, vs Branch
      (base picker, default = repo default branch).
- [ ] From a thread with a detected PR, the PR scope shows description,
      verdicts, checks, and inline review threads; polling refreshes while
      the pane is open.
- [ ] A batch of line comments submits either to the linked agent (one chat
      message) or to the PR as a real review with verdict; replies to
      existing threads send immediately.
- [ ] Draft comments survive app restart; a failed submit keeps drafts and
      surfaces the error in the pane.

## Key Decisions

- **Panes get kinds; RHS dies.** `PaneHost` learns pane kinds (`thread`,
  `review`, `plan`) with draggable splits persisted via
  `appStorage` (server-side `ui_state` in 036580a2; this frontend's own
  localStorage since 26fd27dca, on the pinned transport port). `RhsSidebarShell`,
  `rhsPanelSlot`, and both RHS diff surfaces are deleted when the review
  pane absorbs them. Rationale: one layout system; the RHS width constraint
  was the root complaint.
- **Review pane is thread-linked, optionally standalone.** Opened from a
  thread it keeps that link (comment target = that agent). It can also open
  standalone on a bare PR (`pr://` anchors from `internal/git/forge.go`
  already model clone-less PRs).
- **One engine, two adapters.** Extend `utils/virtual/` rather than build a
  second virtualizer or bolt on overlays. The scroll-ownership contract
  (`frontend-scroll.md`) is the expensive asset; a second engine would be a
  second implementation of it that drifts. New engine capabilities, each
  pure-reducer and unit-testable:
  1. *Mid-list splice compensation* (today: head-splice only): collapse/
     expand of files and unchanged-context regions without viewport jumps.
  2. *Exact-height rows*: a row may declare a known height (lines ×
     line-height when word wrap is off) and skip measurement; measurement
     remains the path for wrapped lines and comment threads.
  3. *Group/range queries*: "which group spans offset X", "offset of key K"
     as engine APIs, powering sticky headers and tree scroll-tracking
     without DOM probing.
- **Row model.** The adapter feeds the engine a flat row list: file header /
  hunk block / inline comment thread / draft editor / context-expander /
  file footer. Sticky file headers come from per-file group containers
  inside the mount window using CSS `position: sticky`. Native browser
  stickiness, no JS scroll-chasing.
- **Diff scopes.** Header scope selector: **Turn** (checkpoint diff),
  **Session** (first checkpoint → worktree), **Workspace** (vs HEAD), all
  existing bindings in `app_checkpoint.go`, plus new **vs Branch**
  (merge-base of current branch+worktree against a chosen base, defaulting
  to the repo default branch; one new Go method beside the existing three)
  and **PR** (lights up when a PR is detected for the branch, or when the
  pane was opened on a `pr://` thread). All scopes share one frontend diff
  model via `parsePatchFiles`.
- **Forge review APIs.** `internal/git/forge.go` gains `PRDetail`
  (metadata, body, verdicts, check summary) and review threads, read by
  part through `ReadPR`, plus `SubmitReview` (verdict + body + line
  comments in one call), `ReplyToThread` and `SetThreadResolved`. GitHub:
  one GraphQL `PRTick` request per tick reads the detail, the
  `reviewThreads` with their line anchors and the head commit's check
  rollup ([reads per tick](forge-transport.md#reads-per-tick)); one
  `SetThreadResolved` mutation carries `resolveReviewThread` and
  `unresolveReviewThread` behind `@include` / `@skip`; review submission,
  file comments and replies are REST POSTs. GitLab: one merge request
  read per tick, with its approvals, discussions with position objects and
  head pipeline rows (GraphQL `PipelineJobs`) as the parts ask; a `PUT` on the discussion itself
  with a JSON `resolved` body.
  Provider specifics stay in `github.go` / `gitlab.go`; the normalized
  types are ours (the same pattern `forge.go` already uses, not the
  Claude/Codex unified-abstraction anti-pattern).
- **Merge lives in the overview.** The overview row leads every PR with
  a Merge section: readiness as one state and a blocker list
  (`PRDetail.Readiness`), the project's merge options
  (`PRDetail.Merge`), approve, unapprove, merge now, auto-merge and its
  cancel, update branch and mark ready as bound methods
  (`app_forge_merge.go`) over `git.ForgeMerger`. The title bar's refs
  line carries only the readiness pill, which jumps to the section.
  Nothing is optimistic: a successful action asks the PR's pump for one
  poll and the pane follows the frame. A failure is one sentence with a
  kind (`git.ExplainForgeError`, code `forge_<kind>` on the wire). Forge
  events (`PRRead.Events`) ride the same snapshot and join the
  Conversation feed. Contract: [pull requests](../specs/pull-requests.md).
- **Polling is Go-owned and keyed by the PR.** `SubscribePRUpdates` when a
  pane enters PR scope; the pump is refcounted per PR key
  (`PRReference.Key`), so N panes on one PR share one poll. Go
  polls ~45s, diffs snapshots, `a.emit`s only on change (addressed by that
  same key); the last unsubscribe stops the pump. A failing fetch, the
  first one included, never fails the subscribe: the pump carries the
  failure (a caller-safe summary with a log id, and its kind) and retries
  on a doubling delay from 5s up to the interval, and the pane loads its
  diff when the recovery frame brings the first snapshot. A rate limit
  instead holds every poll until its resume time, and one transient
  failure over a snapshot on screen is not shown unless the retry fails
  too; each kind has its own surface ([failure
  presentation](forge-transport.md#failure-presentation)). A GitLab merge
  request read with no recorded base (`diff_refs` is null until GitLab has
  computed a new MR's diff) also polls on the retry delay, and the pane
  shows it as waiting until a frame carries the base. The pane reads its PR from
  the workspace's git status; the fast first status marks its PR lookup
  pending (`openPrLookupPending`) and carries the branch's last known PR,
  which the pane loads; with none, it waits on the lookup rather than
  reading empty PR fields as "no PR". No background polling in v1.
- **CI rides the same pump** (`internal/app/app_forge_ci.go`). The pump
  reads the head pipeline on start and re-reads it only while something
  can change: every 10s while a job is queued or running, every 5s while
  a followed job is live on a forge that streams its log (GitLab) or a
  followed job's final log is still being fetched, never while every job
  is terminal (the 45s snapshot re-arms it
  when the head SHA or the check summary moves). Pipeline frames go out on
  `pr:ci_updated` only on change, under the PR's sequence, and the
  subscribe result carries the current pipeline for a joiner. GitHub reads
  every job from the rollup (a `PRTick` that asks for the checks alone) and steps, which only
  the open log view shows, from one REST jobs list per run holding a
  followed job whose steps can still change; GitLab reads the MR view and
  the pipeline's rows (`PipelineJobs`: builds, bridges and external
  commit statuses; only a build has a log). `SetPRCILogFollows` names the jobs a subscription watches:
  the pump downloads each into the backend's log cache (`internal/cilog`,
  a disk store bounded at 512 MiB, least recently used out, a followed
  log pinned) and sends its index on `pr:ci_log` whenever it moves: the
  version, line and byte totals, how many leading lines the version
  before it keeps (`stableLines`), the rows below, and whether the forge
  serves the log yet or a cut download is resuming. It revalidates by
  ETag while the job runs. The text never rides the frame. GitLab serves a
  running job's trace; GitHub serves a log once its blob exists, in
  practice once the job completed, though the jobs API can still call the
  job running then
  ([measurements](../references/forge-api-measurements.md#logs)). A log
  the forge answers 404 for is a wait, not an error: asked at the job's
  cadence while it runs (every 10s on GitHub, which answers 404 for a
  running job's whole run), and once it completed every 5s for six tries,
  then every 45s while the job stays followed. The pause, dedup, caller-safe error and
  connection-cleanup rules of the snapshot pump apply to all of it; `RefreshPRCI` and a re-sent follow
  are the manual refreshes and run while paused. The frontend sends the
  union of the jobs its panes show per CI key (`prReviewCIFollows.svelte.ts`):
  a PR's head pipeline, or a repository pipeline the Pipelines tab follows
  through `SubscribePipeline` (`pipelineCI.svelte.ts`). One CI subject
  state (`ciSubject.svelte.ts`) drives the chips and the log view for
  either.
- **The CI log view** (`ReviewCILogView.svelte`) shows a job's log as one
  collapsible row per GitHub step or top-level GitLab section, as the
  backend's index lists them (`internal/cilog/sections.go`). A GitHub
  step's start time is floored to the second and several steps often
  start in the same one, so each log line's own RFC 3339 time bounds
  where a step can begin and the line the runner writes when a step
  begins (`##[group]Run ...`, `Post job cleanup.` and the like) decides
  inside that second; skipped steps are not listed, and steps not reached
  yet are listed as pending, before the log exists too. GitLab sections
  nest; nested ones stay inside their parent's row, lines outside every
  section form rows of their own, and markers are never shown, saved or
  sent. Each row shows its status, name and duration (a running one, its
  line count), and has Copy and Send to chat for its text alone: read
  from the backend and inline up to `CI_SECTION_INLINE_MAX_BYTES`
  (64 KB), otherwise saved whole by `SavePRCIJobLogSection` and named by
  path. Nothing expands on its own; the expanded set lives in the pane's
  review store, per job, and each log open starts collapsed. Save to file
  copies the cached log whole; Send to chat in the header covers the
  whole job.
- **The view holds a few viewports of lines, whatever the log's size.**
  An expanded row's lines are list rows of at most one 200-line block
  (`CI_LOG_BLOCK_LINES`). A row that mounts in the render window reads
  its block through `GetPRCILogLines` (at most 2000 lines and 1 MiB a
  call); until it lands the row is a placeholder of the lines' height,
  and a failed read shows in place and is read again when the row mounts
  again. Blocks live in `ciLogBlocks.svelte.ts`, least recently used out
  past 24 blocks or 8 Mi UTF-16 units, never one a mounted row holds. A
  new version keeps the blocks inside its `stableLines`, the last block
  of a growing log reads only its new lines, and any other block keeps
  showing its old lines while it reloads, so a followed log does not
  flash. A line over 64 KiB is shown clipped there with an inline mark;
  Save to file and the section save keep it whole.
- **Following.** The list opens at its end and follows growth through
  the shared stick-to-bottom controller, wired over `LongListVirtualizer`
  as chat wires it; a reader who scrolls away keeps their place, and
  expanding or collapsing a row holds that row where it is.
- **Persistence stays lean.** PR snapshots live in memory per PR key.
  Only comment drafts touch SQLite: the existing `diff_review_comments`
  table extended with target + PR anchors (`commit_sha`, `side`,
  `thread_id` for replies), so a half-written review survives restart.
- **Comment flow.** Gutter "+" opens an inline draft editor (a virtualized
  row). Drafts batch across files; one submit action with target picker:
  - *Linked agent*: extends the existing `SendDiffReviewComments` saga.
  - *The PR*: `SubmitReview` with Comment / Approve / Request changes.
    On a backend with capability `pr-review-drafts.v1`, `SubmitPRReview`
    takes the draft ids, posts their stored text and marks the posted
    ones sent in the same call, one submit per PR at a time
    (`internal/app/app_pr_review_submit.go` owns the contract). An older
    backend gets the comments and the pane marks them after.
  Drafts clear only on confirmed success; failures surface in the pane and
  keep drafts (errors are user-facing state). Only the backend says what a
  submit did: its answer, or after a lost answer its record of the
  attempt (`GetPRReviewSubmitOutcome`, by the attempt id each press of
  Send mints). The pane never infers it from drafts reading as sent.
  "Not posted" needs proof: the request never left the process, or the
  forge refused it in full with a 4xx (`forgeapi.WriteNotApplied`).
  Anything else is unconfirmed: the drafts stay drafts and the pane says
  the review may already be on the PR. A GitLab publish whose answer was
  lost is settled by reading the pending draft notes. A submit runs to
  its outcome whatever the client does, inside its method budget: near
  the budget it starts no further forge request, and a part it never
  started is reported as not posted. A review that was
  not posted, or is unconfirmed, keeps its summary and verdict in the
  send strip, which stays while either is set. The pane is keyed by
  thread and workspace while its PR follows git status, so whether the
  PR changed has one owner, `stores/reviewPRIdentity.svelte.ts`: per-PR
  state is kept per PR through it or keyed by it and dropped on its
  change ([Pull requests](../specs/pull-requests.md#edge-cases)).
- **Agent context rule (deterministic, no toggle).** If the target thread's
  workspace is the diff source (commenting on that agent's own live work),
  keep today's lean prompt. The agent sees the diff in-turn. Otherwise
  (fresh thread, or any PR scope), the prompt includes per-comment anchored
  hunk excerpts plus the diff source reference (PR number/URL or checkpoint
  range) so the agent can fetch the rest itself via `gh`/`git`.
- **Send now or hold.** With `pr-comment-actions.v1` in the PR scope, a
  new comment and a reply each post now or are held as a draft, the
  primary following whether the pane holds drafts; a held reply is a
  draft of its thread and goes with the batch. The gates, the reply
  composers and the held replies are `stores/reviewCommentActions.svelte.ts`;
  writes posted now settle by the pump's seq
  (`stores/reviewCommentWrites.svelte.ts`). The product
  contract is in [Pull requests](../specs/pull-requests.md#sending-and-managing-comments).
  Elsewhere a reply posts now and a line comment is a draft. A thread's actions
  sit at its foot as on the forges: a reply field that opens the composer,
  **Copy** (the location and every comment as text, for pasting into an
  agent composer) and **Resolve** / **Unresolve**.
- **Suggestions, reactions and preview.** With
  `pr-suggestions-reactions.v1`, `stores/reviewCommentExtras.svelte.ts`
  composes the pane's slice: Apply and reaction chips run through one
  operation runner (`stores/reviewForgeOps.svelte.ts`) that keys each
  write by the PR and its chip or suggestion, settles it by the pump's
  seq as the posted writes do, and routes a failure to its surface, a
  held toast (`stores/lostWrite.ts`) or nowhere. A comment body renders
  through `ReviewCommentMarkdown` as one Markdown document: each fence
  at the lines the backend reports (one parser, `internal/mdsuggest`,
  also behind a preview's `ParseCommentSuggestions`) is marked in its
  info string (`utils/suggestionMarks.ts`) and `ChatMarkdown`'s
  `codeClaim` renders it as a `ReviewSuggestionDiff`; find skips the
  marked fences through the same projection. The replaced lines come from the forge or the
  diff's resident text (`utils/suggestionLines.ts`). Each editor's
  Preview state (caret and box height) lives in
  `stores/reviewEditorPreview.svelte.ts`, keyed as the editor's text is.
  The product contract is in
  [Pull requests](../specs/pull-requests.md#suggestions-reactions-and-preview).
- **Transport classification.** Every new App method that reaches a forge
  or runs `glab`/`git` annotates `//ao:scope git:operate`, so only a
  session granted that scope reaches it.
- **Find searches the view on screen.** `ReviewPaneFind.svelte` registers
  the pane's find provider under `ReviewPane`'s `findKey`: the companion's
  layout pane id, or the Pull requests page's detail region key. The diff
  and the conflict view are scanned in memory by `utils/reviewFindScan.ts`
  in slices that yield, with the count growing while `pending`; it covers
  header paths, line text without the gutter, expanded hunk-gap lines,
  folded conflict lines, draft bodies, and PR thread comments as their
  markdown renders (`chat/markdown/markdownFindText.ts`), in row order.
  Text the patch budget evicted is read back through `whenResident`. A CI
  log is searched by `SearchPRCILog` (`cilog.Store.Search`, bounded and
  cancellable). Matching is `utils/findMatch.ts` everywhere (trimmed
  literal, each code point folded to its simple lower case);
  `stringsx.FoldForFind` folds the same for the CI log and thread find, held by
  shared vectors. A step expands what hides its match (a collapsed file, a
  resolved thread, a conflict fold, a closed log step). A match is in view
  only inside the scroller on both axes. With wrap off, the one line
  shifted sideways is the line that clips the current match, derived from
  it; every other line, and every line once there is no current match,
  reads from its start. A content, filter
  or view change, or a `<details>` in a comment opened or closed by hand,
  re-runs the query in place and keeps the current match by identity; a
  current match that is gone gives way to the next surviving one, else the
  previous, painted where it is. Only a new query's count grows as it
  scans; a recount shows the matches it replaces, marked pending (in words
  for a screen reader), and swaps its result in whole when it ends. A
  match is a logical identity: its file's path, its element (a line by
  side and number, a conflict marker by its place, a draft by id, a thread
  comment by thread and forge id), the run of the element's text it is in
  (a comment's runs numbered in walk order, a closed `<details>` body's
  included) and its index in that run. Whether it is present now, and its
  file index, row, fold and index among the element's painted matches,
  are found in the content shown at each paint, shift and reveal by the
  scan's own matching rule (`utils/reviewFindRows.ts`, `utils/ciLogFind.ts`
  for a log line, counted in the text AnsiText shows, `utils/ansiText.ts`,
  whose escapes the backend's search hides too), so a recount never
  paints, shifts or reveals a match the content no longer has. Such a
  recount never scrolls; only a new query's first match and a step bring
  a match on screen, and that reveal is asked again at every publish, swap
  and content change until it completes once, which is when the painted
  match is in view: a log line whose block has not loaded is waited for,
  and a block that fails to load puts its error in the bar. A step's
  reveal that nothing has shown when its match goes at the swap passes to
  the survivor, asked once a host call still in flight ends. A comment is
  projected with the parse and sanitizer options ChatMarkdown renders it
  with (`chat/markdown/chatMarkdownOptions.ts`). Mermaid, math and
  attachment chips carry `data-find-skip`, so they are neither counted nor
  painted.

## Open new-comment editors

An open new-comment box (an editor with an id, its text, focus and row
keyed by that id) is on its line only while exact identity proves it:
the file version its line was proven in (git's blob id of the posting
side, or the byte-identical file section when the patch names no blob)
is the version the new diff shows (`utils/editorPlacement.ts`). Text
never proves a line. The contract the reader sees:

- Proven same line: nothing visible happens; the box moves with its line.
- Not proven: the box stays in its file, in place on screen with its
  focus, caret and text, after a suggested row (the one row on its side
  with its text, else the row with its line number, else the nearest).
  It says "The file changed under this comment." and offers "Use this
  line" (the row shown, as if opened there now) and "Move" (the next line
  the reader opens a comment on takes the box; Cancel, Escape and Back
  disarm it). It cannot be saved until then, and returns to its line by
  itself when a later diff proves it, unless the reader chose one.
- An editor shows wherever its file shows: a collapsed file or one the
  type or test filter hides hides it, with its text kept.
- Only an editor whose file is not in the loaded diff shows in the group
  "Comments on files not in this diff", with its path, its text, "This
  file is no longer in the diff.", "Copy text" and "Discard"; it returns
  to its file when a later diff has it again.
- A box on a line number several rows of its file share (an Edits file
  that changed the same line twice) says "This line appears more than once
  in this view, so a comment cannot be attached to it." and offers only
  "Move": a saved comment names a coordinate, not a row
  (`patchRows.namesOneRow`, used by saving and relocation alike).

A comment on an unchanged line is saved with both its old and new numbers,
whichever half of a split row it was written on, and the review posts it
as that line: GitHub on the right at its new number, GitLab with
`old_line` and `new_line` both set; a draft saved before this with one
number there still shows on its line and is left out of the review.

A gutter add button and "Use this line" act on the row, suggestion and
diff that were on screen when the press began (`utils/seenActivation.ts`):
a press begun before a reload is refused, and the next press works. A
refresh leaves focus on the editor control that had it. An editor whose
file a reload renamed finds it by the `rename from` path the parser
recorded, reading no file's text.

A save is checked synchronously against the diff on screen (its subject,
source and head, committed with its files), never against the controls'
subject while another loads. Rows an expansion supplied carry no version
proof: an editor on one saves in the load it was opened in and is not
proven at the next. Verified expansions would need a backend change.

A range editor is a new-comment editor placed at the range's last line;
its first line and origin are part of its record and kept only while the
editor stays on the same anchor, so a relocation drops it back to one
line. `utils/reviewRange.ts` checks a span against the file as loaded,
before expansion.

The other open editors are virtualized rows too, and their text and open
state live in the review state the same way: a sent comment's edit and
its delete confirm, keyed by thread and comment id, and the
Conversation's PR comment field (`sentComments`), a reply's composer
(`replyBodyFor`, `replyOpen`) and a held reply's edit (a draft's,
`draftEditBodyFor`). Each write's pending state and error are keyed the
same way (`commentWriteKey`), so a remounted row shows them. Find skips
a sent comment open in its editor as it skips an open draft.

## Edge Cases

- **PR head moves mid-review:** poll detects a new head SHA → non-blocking
  "PR updated, reload" banner. Drafts stay anchored to the old SHA (valid
  for the API); after reload, drafts whose lines vanished are flagged
  orphaned, never silently dropped. An open new comment's box follows the
  reload as described under "Open new-comment editors" below.
- **Resolved threads:** rendered collapsed at their anchors, toggleable.
  Outdated is a marker, not a state: an outdated thread keeps its resolve
  state, stays at its anchor while the diff still has the line, and
  groups under the file header once it does not (GitHub reports no
  current line for an outdated thread; the original line is shown).
- **Huge diffs:** files over a line threshold and lockfile/generated files
  render collapsed by default; the virtualizer handles the rest.
- **Context expansion (`···`):** available only when the commit exists
  locally (thread workspace or clone), served by `git show`. Forge-API file
  fetching for pure-remote expansion is an explicit follow-up, not v1.
- **`gh`/`glab` missing or unauthenticated** (no login to read the
  forge token from): the failure's kind is `setup` and the pane shows its
  message, which names the login to fix, in its own banner, never a
  silent empty view and never "Retrying".
- **Merge conflicts (added 2026-07-05):** detection is part of PR scope.
  `PRDetail` carries normalized mergeability (GitHub
  `mergeable`/`mergeStateStatus`, GitLab
  `has_conflicts`/`detailed_merge_status`) and the poll re-checks it; both
  providers compute it lazily, so `UNKNOWN`/`checking` is a transient
  "re-poll" state, never "no conflict" (spike FINDINGS §19). The PR header
  shows a conflicts badge. VIEWING conflict content is a follow-on (phase
  5): neither provider exposes conflict content over API (GitLab's
  `/conflicts` endpoint 404s; GitHub has only the boolean), so the viewer
  is local-only: `git merge-tree --write-tree <base> <head>` (git ≥ 2.38,
  zero worktree mutation; exit 1 + stage entries = conflicted paths) and
  `git show <tree>:<path>` renders the marker version through the review
  pane's line-block surface (read-only, no comment anchors). Clone-less
  `pr://` threads get detection only.

## Non-Goals

- **Merge from the app.** Deliberately out of v1.
- **Background polling / watched-PR badges.** Polling only while a pane is
  subscribed.
- **Pure-remote context expansion** (fetching file contents via forge API).
- **Reusing `TimelineVirtualizer.svelte` for diffs.** The chat adapter
  stays chat-only; the engine core is the shared layer.

## Constraints

- Engine changes must preserve the `frontend-scroll.md` contract: the
  engine never writes `scrollTop`; compensation is reported, the scroll
  controller owns every write.
- Frontend memory stays bounded by the visible window (Core Principle 4):
  highlighting is file-level backend span metadata cached in
  `stores/diffSpanCache.svelte.ts` (originally the Shiki worker pool);
  full patch text is parsed but only windowed rows render.
- SQLite remains a cache: no PR data persistence beyond comment drafts.
- Per spike policy (`docs/references/spike-policy.md`), the GraphQL
  `reviewThreads` shape and the review-submit REST call are verified in an
  isolated spike before porting, not guessed. Same for the GitLab
  discussions API.

## Phasing (each independently shippable)

1. **Pane foundation**: pane kinds in `PaneHost`, draggable persisted
   splits and migrate `plan` to panes.
2. **Engine features**: mid-splice compensation, exact-height rows,
   group/range queries; reducer unit tests.
3. **Review pane, local scopes**: tree + continuous scroll + stacked/split
   + comments→agent for Turn / Session / Workspace / vs Branch. Absorbs
   both RHS diff surfaces; **the RHS system is deleted in this phase.**
4. **PR scope**: forge review APIs, per-PR-key polling, PR header /
   verdicts / checks / conflicts badge, inline threads, submit-review,
   immediate replies, send-thread-to-agent.
5. **Conflict viewer**: local `git merge-tree` conflict listing + marker
   rendering in the review pane (see Merge conflicts edge case). Requires a
   local clone; detection alone ships in phase 4.

## Migration/Removal

| Old Code | New Code | Action |
|----------|----------|--------|
| `RhsSidebarShell.svelte`, `RhsSidebarResizer.svelte`, `stores/rhsPanelSlot.svelte.ts` | pane kinds in `PaneHost` | DELETE (phase 3) |
| `DiffPanelDrawer.svelte`, `diff-panel/*`, `stores/diffPanel.svelte.ts` | review pane local scopes | DELETE (phase 3) |
| `DiffSidebar.svelte`, `LazyDiffSidebar.svelte`, `DiffSidebarBody.svelte`, `DiffSidebarFile.svelte`, `utils/diffSidebarVirtualizer.svelte.ts` | review pane | DELETE (phase 3) |
| `stores/diffReviewComments.svelte.ts`, `app_diff_review_comments.go`, `internal/diffreview/` | extended with targets + PR anchors | MIGRATE |
| `utils/patchFiles.ts`, syntax spans (`stores/diffSpanCache.svelte.ts`, backend `internal/highlight`; replaced the Shiki worker pool), `diffLineTint`, `payloadExpansion` | reused by review pane | KEEP |
| `internal/git/forge.go` + `github.go` / `gitlab.go` | extended with review APIs | MIGRATE |
| `app_checkpoint.go` diff bindings | reused; + one vs-branch method | KEEP |

## Testing Strategy

- **Engine:** reducer unit tests for the new invariants. Mid-splice keeps
  the viewport anchor stable; exact-height rows are never measured; group
  queries agree with computed offsets. Same style as existing
  `utils/virtual/` tests.
- **Forge:** parsing tests against recorded GitHub GraphQL answers
  (`internal/git/testdata/github-pr-tick-*.json`) and GitLab REST JSON
  fixtures; error-path tests for a missing or signed-out login.
- **Prompt builder:** table tests for the lean-vs-rich context rule in
  `internal/diffreview`.
- **Frontend:** vitest for tree↔scroll mapping, scope switching, draft
  lifecycle (persist, orphan flagging, clear-on-success only).
- **Integration:** pane split persistence across restart via `appStorage`;
  end-to-end local-scope review → agent message content.
