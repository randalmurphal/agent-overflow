# Product decisions

Product choices that code alone does not establish belong here or in their
owning spec. Mechanisms belong in architecture docs or code contracts, with
area guides routing readers to them. Keep only current decisions and the
reason needed to apply them; do not add work logs or verification history.

Where a spec already owns a decision, link to it instead of copying the rule.
A new user instruction can supersede a recorded decision. Existing behavior
alone does not establish intent.

## Working style (owner rulings that shape every change)

- Clear improvement with no negatives: proceed without asking. Any
  user-visible trade-off or product call: hold and ask.
- Restart of a provider session is a last resort. Never route a config
  change to the restart path when a live retry exists
  (`internal/provider/claude/AGENTS.md`).
- Before changing behavior whose purpose is unclear, inspect the current
  implementation, tests and relevant product decision. Use history to find
  intent, then verify whether it still applies.
- Codex second-opinion reviews are for large changes only (feature waves,
  subsystem reworks, wide refactors); routine fix waves get Claude-owned
  review.
- Never publish or offer a Claude Artifact (a hosted claude.ai page). A
  page for the owner to view is a local `.html` file.

## Performance and memory

Do not trade rendering performance for lower memory usage. Preserve the visible
work of mounted panes. Do not
condition optimizations on a pane being hidden or off-screen; returning to a
pane must remain immediate. Forced garbage collection is a diagnostic, not an
active-memory optimization. Do not enable `NetworkServiceInProcess2` as a memory
workaround because it changes the sandbox boundary.

Measurement methods and interpretation belong in
[the performance reference](../.claude/skills/perf-investigation/REFERENCE.md).

Chromium's vblank frame pacing stays the default on Windows. A machine
driving monitors at different refresh rates can present every slow glide
with a periodic hitch that no animation-frame trace shows; Settings >
Performance > Disable GPU vsync opts that machine into timer pacing
(`--disable-gpu-vsync` on the app window and the browser pane, applied on
the next launch). It is an opt-in, not a default or an automatic detection,
because vblank pacing is the better clock wherever it works. The scroll
spring is not the lever for this symptom: a CSS animation with no JavaScript
hitches the same way.

## Background maintenance

Nothing the app does to maintain its own storage may be noticeable. No visible
wait at boot, at quit or in use; no write stall beyond about 100 ms; no read
stall at all. Maintenance work is paced into chunks that fit that budget and
yields between them, and it is deferred until the app is settled rather than
run on a fixed timer after launch. Reclaiming disk space has no deadline:
freed pages are reused by later writes, so a pass that stops early or never
qualifies costs nothing.

`VACUUM` is not run by the application. Mechanisms and measurements are in
[the SQLite store document](architecture/sqlite-store.md#free-space).

One-time data fixes are migrations in the chain, run once and version-gated
(ruling 2026-09-23). Work too long for a synchronous migration gets a deferred
paced phase after open, and only then. No sweep, timer or standing job may
exist to fix a one-time state; a sweep only does work that recurs by design
(retention, reclaim). A phase never abandons an item: a run skips a failing
item so it can finish, but the phase is not recorded as done, the failure
count and first error persist beside the watermark, the user gets a notice,
and every later start retries, with no attempt cap (ruling 2026-09-23).
Mechanism in
[the SQLite store document](architecture/sqlite-store.md#deferred-phases).

## Startup

- A boot never shows an empty catalog while a computer may still answer.
  Until this computer's threads and projects have answered, the sidebar shows
  a loading row for it, naming its boot phase while it is starting, or its
  error with Retry, while a load can make progress; while this computer is
  unreachable the row is gone, since the banner says so and carries Retry.
  The empty-list message appears once every visible computer has loaded or
  been unreachable for 30 seconds; rows already held stay visible.
- A paired computer's connection and load state show only in the Projects
  menu, one plain line per computer: connected, connecting, offline with when
  it was last reached, or the reason its lists could not load with Retry.
  With the menu closed, the Projects section shows nothing about a paired
  computer but its rows, so one that is off or keeps dropping adds no line,
  spinner or color there. Its thread rows dim, and its banner shows, only
  after it has been unreachable for 30 seconds without a break, and both
  clear when it is reached; the composer in one of its threads says at once
  that a message cannot be sent (ruling 2026-11-21). Transient connection
  banners (checking, syncing, reconnecting, disconnected, and paired outages
  returning from the background) stay hidden until the connection has gone
  4 seconds in the foreground without inbound progress; terminal refusals,
  protocol mismatches, restart startup progress, and notices show immediately
  (ruling 2026-12-29).
- A computer's projects, the threads under them and their groups list in the
  sidebar as one set, with no exception. A computer that has never listed a
  complete tree shows no project header, no project row and no New Thread
  button, only its error with Retry. A computer that has listed one keeps
  that tree, with its error beside it while a read fails. Nothing from a
  failing attempt reaches the sidebar. A complete tree is all three catalogs
  answered in one round, or, for a computer whose reads all fail, the last
  tree it answered together plus the changes pushed since. The replica
  keeps only that tree across a restart: rows answered apart, rows of a
  partial round and pushed changes alone never make one and are never
  written over it. The replica writes a computer's three catalogs
  together, so the three it holds, an older build's included, list as that
  computer's tree. The price is accepted: a computer whose thread list keeps failing
  shows none of its projects, which a half-arranged list would show and then
  rearrange (ruling 2026-11-21).
- Readiness reports progress. A starting backend names its phase, step and
  elapsed time, and a boot right after an in-app update reads as finishing
  that update. The launcher's loading page, the startup screen and the
  sidebar show the same sentence. The update record is the only source of
  that version, so a boot the record does not name shows an ordinary start.
- An in-app update migrates the database in a trial over a snapshot on every
  platform: macOS, the Linux desktop, Windows and a supervised serve host.
  The new version is kept only once it has booted fully. A failure, 30 s
  without observed progress, or the 30 minute ceiling restores the snapshot,
  keeps the previous version and reports the reason. No boot migrates an
  existing database live: one that would, outside an update, runs the same
  snapshot and trial first. An update to a version that predates the trial
  keeps the framework's swap. Mechanism in
  [the update spec](specs/app-update.md).
- A migration or update trial that failed does not run again on its own.
  The next launch of the same build over the same database schema version
  shows the stored reason and phase with Retry; a different build or schema
  version runs normally, and a trial that succeeds forgets the failure
  (ruling 2026-09-24). Mechanism in
  [the update spec](specs/app-update.md#failure-memory).
- The Windows launcher fails a boot only when it makes no observed progress
  for 30 s, and names the stalled phase. A heartbeat alone is not progress;
  a new step, a database or WAL size change, or the process doing CPU or
  storage work is. A slow boot that keeps working is never torn down; one
  blocked on a lock is.
- Heavy post-boot scans, such as the search index build, wait for the first
  client's `ListThreads` and `ListProjects` answers, or 15 s after the backend
  starts answering when no page reads.

## Streaming and reveal

- Nothing skips, rushes, or pops the readable reveal drain. A backlog-skip
  was built and rejected outright; the queue self-corrects through wire
  gaps (`PerItemSmoother` header pins it). Ceiling for a reasoning ticker
  under an overspeed wire: about 2x.
- A hidden page has no readable drain. Every timeline snaps to its received
  text when the page hides, after each item-event flush while it stays
  hidden, and when it shows, so completed rows settle and release their text
  instead of parking in a smoother until the page returns.
- Large subagent, wait-group and command output bodies can scroll inside
  the transcript.
- Windowing may unmount a focused row and leave focus on the document
  body. For intentional keyboard navigation, use the
  [focus handoff](architecture/virtual-lists.md#navigation-and-focus).
- Keep [scroll layer promotion](architecture/timeline-rendering.md#composer-and-row-layout)
  stable. Changing promotion on a mounted element can flash while it
  rasterizes again.
- A resume, reconnect, or stall discontinuity glides only for a short tail
  (at most 160 CSS px and 25% of the usable viewport, roughly 4 to 6 lines)
  and snaps cleanly to the measured bottom for anything larger; "jump to
  one viewport short, glide the rest" was rejected (ruling 2026-12-29,
  replacing the earlier full-viewport glide threshold).
- Nothing force-snaps hidden panes in the background; visible-again must
  simply already be right.
- The loaded timeline window is a bounded range around the reader, not a
  tail. A window cut never drops a row the viewport shows, at any count;
  anything outside the window is one page away and scrolling toward it
  always loads (an upward gesture pages older even at the very top and in
  a window too short for the scroll geometry to express direction).
- Text Claude discards after a stalled response (`abandoned_blocks`,
  [claude-wire.md §abandoned_blocks](references/claude-wire.md#abandoned_blocks-a-response-cut-short-21300)) stays in
  the timeline as it streamed, muted, with a note after it; the reply
  continues below. Nothing disappears and nothing re-streams in its place
  (ruling 2026-10-16). The rows are not rewritten: the note is its own row
  naming them, and a read of a row it names serves the row marked
  (`Item.discardedBy`) whether or not the note is in the loaded window.
  The note is an activity-run member like any notification: it joins the
  run of discarded reasoning or tool rows, and after discarded prose it
  opens the run the retry continues (ruling 2026-11-29, replacing the
  2026-10-21 ruling that it stands alone there).
- Every notification row is an activity-run member wherever it lands, as
  a tool row is: after prose or the person's message it is a run of one,
  and a collapsed run of one notification shows that notification's line.
  A collapsed run that holds a warning notification shows its
  notification term in the warning color. The reply that follows such a
  run takes the response divider, as a reply after any run does (ruling
  2026-11-29).

## Sidebar, threads, drafts

- Changing a draft's project in the thread carries its composer content,
  attachments, captured terminal text and selected settings. The destination
  starts with that project's ordinary workspace defaults. The emptied source
  follows normal draft cleanup, including retaining an existing worktree draft.
  Sidebar navigation and New Thread remain separate actions. Moving to another
  computer clears the source-plan acceptance link; the prompt remains intact
  and the original plan stays unaccepted.

- The sidebar lists a never-sent thread only while it is real: it has draft
  content, a bound worktree, a ticket link (ruling 2026-11-25) or an item
  (an app notice or error counts), or is a terminal or a fork being
  prepared (owner ruling 2026-11-15). A thread
  with a spawn relation is real too: one a spawn made, here or from another
  computer, and one that spawned a thread. A screen
  opened later and a screen already open list the same threads. A staged
  workspace choice is that screen's own state and lists nothing until the
  worktree is bound. The screen typing into a new thread lists it as soon as
  it holds text. A never-sent thread that loses what made it real leaves
  every sidebar and stays in the panes showing it, and empty-draft cleanup
  never deletes a thread the sidebar lists. The rule is `threadRealClause`
  in `internal/store/threads.go`.

- Sidebar status tiers run needs-attention, running, completed (unread),
  then read (owner ruling 2026-11-16). Completed sits below running so
  that opening a completed row, which reads it, never moves it past a
  running row. A pin orders rows and is never a status: a pinned parent
  shows and sorts by its busiest child. An expanded group cuts its members
  with the project's preview rules. The order is in
  `frontend/src/lib/utils/sidebarTree.ts`.
- The focused pane is the only screen that marks a thread read without
  the person asking, and only while the person can see it: the page is
  visible, the app's window is in front, a connected browser's lock cover
  is down, and on the compact layout the strip shows the focused pane,
  not the list or another pane. A companion that is not a thread of its own (review, plan,
  browser, the terminal mirror) counts as viewing its source thread,
  focused or shown. On a computer running this release, loading a thread
  into a pane (a click, a restore, a reload, an unfocused pane) reads
  nothing.
  Focus inside the built-in browser's native page may leave the app page
  without focus, which defers the read until focus returns to it.
  Completed, Failed, Interrupted and an attention flag all follow this
  rule: while the person is in another app, the focused thread keeps its
  pill or flag line, and a flag raised there is still pending when its
  turn ends, so it notifies. The read lands when the person comes back
  (`isFocusedPaneAttended` in `frontend/src/lib/stores/screenPresence.ts`).
  The phone shell's biometric lock cover is part of the same rule: a thread
  under the cover stays unread until the person unlocks, so notifications on
  other devices are not withdrawn behind a locked phone screen. A read the person earned
  reaches the thread's computer even if the pane moves on or closes
  (`persistThreadRead` in `frontend/src/lib/stores/threads.svelte.ts`).
  It carries the newest completion, flag or error time the pane held,
  and the thread's computer never stamps past it
  (`MarkThreadReadShown`). So a read whose write runs late, when an
  earlier write for the thread settles, when a pending grant answers,
  after a reconnect or behind the store's writer, leaves news timed after
  that time unread and its flag pending, even if by then the person
  looked away or the pane shows another thread. A computer on an earlier
  release stamps a read through whatever the thread holds when the write
  runs, and marks a thread read when a pane loads it.

- Multi-computer ownership and UI follow [Connected computers](specs/connected-computers.md): frontend-local preferences, selectable host configuration, portable conversations, optional peer tools, and machine names in the existing metadata row. No additional sidebar attention feed or artifact dashboard.

- Message nav rail: one position claim at all times (one current tick, the
  dot only when no user message is visible, and the dot does not track the
  fisheye); ticks never compress, overflow is a clipped sliding
  window, arrows exist only while their end tick is clipped out (a
  position-based alternative was reviewed and rejected); the bottom arrow
  jumps to the latest message, not to bottom; thread-edge overrides force
  the edge tick only at the thread's edge.
- `ThreadTitleContextItems` takes the literal first user-role row,
  `wire_only` included; do not add a reader-authored filter there.
- A thread deliberately renamed "New Thread" re-heals its title; there is
  no "user named this" bit, and that is intended.
- A thread's workspace follows a move the PROVIDER makes mid-session
  (Claude's `EnterWorktree` / `ExitWorktree`): the row updates from the
  tool's structured result, the live session is not restarted, and the
  transcript follows the CLI's own relocation (settled at the next
  session start only when row and file disagree).
  A directory the row cannot represent (outside the project's worktrees)
  is refused with an error on the thread, not recorded.
  See `docs/references/claude-wire.md` §E10.
- A removed worktree's threads move to the project root (Base) and their
  sessions stop; nothing restarts them, and the next send starts them
  there. Neither CLI exits when its cwd is deleted, and a restart would run
  work nobody sent. This holds for every removal: in-app, a workflow's,
  Claude's `ExitWorktree remove` in another thread, and one made OUTSIDE
  the app (a terminal's `git worktree remove`, `rm -rf`, another tool),
  detected by a watch on git's worktree registry (`internal/worktreewatch`,
  `internal/app/app_worktree_watch.go`) that runs for every project whether
  or not a pane is open. The thread running `ExitWorktree` keeps its
  session from the tool call on, since it moves itself. The in-app removal
  refuses busy threads; a workflow's cleanup keeps its own force rules. A
  removal that did not wait for idle threads stops a running turn as
  interrupted, its background tasks show as died like an app restart, and
  queued messages return to the composer. A removal the app did not
  perform (Claude's, or one made outside) puts a warning notice on each
  moved thread, at its own timeline position, saying who removed the
  worktree and that it now runs in Base; so does the merged-PR cleanup
  below, with a neutral notice. A removal the user asked for says nothing.
  Notices name the worktree by its directory and the project root as Base,
  never by path. Terminals opened in the worktree
  close, and one `worktree:removed` event moves draft placeholders on it to
  Base on every client. A project whose root is itself gone is left alone;
  there is nothing to reattach to.
- A worktree git still registers whose directory is gone stays in the
  workspace picker, marked missing. The app never prunes it: a directory
  that is only unreachable (an unmounted drive) would lose its
  registration. No thread can enter it, and its Remove deletes git's
  registration alone, without the uncommitted-changes check a present
  directory gets.
- When a thread's pull request merges, its linked worktree is removed and
  its threads move to Base (user ruling 2026-10-13). The app tracks the PR
  a thread's worktree branch has OPEN when a lookup finds it (git status,
  the app's own create, an agent's `gh pr create` / `glab mr create`), and
  never adopts a merged or closed PR found by branch name. Only a PR whose
  head is the origin repository itself counts, here and in the header
  badge: a fork's PR from a branch of the same name is someone else's. A
  merge is the forge's merged state; a PR closed without merging changes
  nothing until a lookup sees it open again. It acts once per PR, and only
  when the thread runs in a linked worktree (never the project root), no
  user message in it is newer than the merge, the branch has no open PR
  now, and nothing runs in the worktree: every thread in it is idle, and
  no composer shell command, open terminal or setup recipe runs there (it
  waits while one does); the branch, the user's messages and the threads in the worktree
  are checked again with the threads locked, immediately before the
  removal. Unpushed commits do not block, since the local branch keeps
  them; uncommitted changes, untracked files included, keep the worktree
  with one warning notice and are never forced. Files git ignores are not
  counted and are deleted with the worktree (user ruling 2026-11-15). A
  `git worktree lock` with no reason (Claude Code's `EnterWorktree`) or
  with one Agent Overflow wrote is lifted; a lock with any other reason is
  a person's, and keeps the worktree with one warning notice ("Kept
  worktree fix-pr-diff-fetch: it is locked.") (user ruling 2026-11-15). A
  removal the user asks for lifts any lock. Moved threads get "PR #90
  merged. Removed worktree fix-pr-diff-fetch; this thread now runs in
  Base." (GitLab "MR !12"); a kept worktree gets "PR #90 merged. Kept
  worktree fix-pr-diff-fetch: 3 uncommitted files." once. A removal git
  refuses is told once ("Kept worktree fix-pr-diff-fetch: removing it
  failed.") and retried with a growing wait; the removal notice follows if
  a retry succeeds, and after five tries the worktree is kept. A worktree
  with initialized submodules, which git removes only by force, is kept at
  once ("Kept worktree fix-pr-diff-fetch: it has submodules."). No card, banner, toast or button. A worktree already
  gone counts as done; the worktree registry watch reconciles it. A
  failure to read a thread or the forge is retried later, never taken as
  a reason to skip. The periodic state read follows "Fetch remotes in the
  background": off, the app reads no PR state on its own, and a turned-on
  setting picks up what merged meanwhile at its next pass, without a
  restart. A lookup of a thread on screen that stops finding its PR still
  reads that PR once, and the create paths still look the branch up.
  Mechanism:
  [forge transport](architecture/forge-transport.md#merged-pr-worktree-cleanup).
- A branch's PR/MR stays in the header badge, the git menu and the review
  pane until the forge answers that the branch has no open PR (user ruling
  2026-10-14). Opening a thread asks the forge again but keeps showing the
  last known PR meanwhile; a failed lookup keeps it, with the error in the
  git menu item's tooltip, and is retried on its backoff while the thread
  is open. Only
  an origin re-pointed at another repository drops it without an answer.
- Draft worktree and branch operations are DISK state, not thread state:
  project-scoped RPCs, bound to the thread at send or creation. Accepted
  consequences: an abandoned draft's worktree stays in pickers; a restart
  loses unbound setup runs and staged intent.
- A terminal thread lives as long as its shells. When its last terminal
  exits, its computer deletes it whether or not a client is connected, and
  it leaves the sidebar and every pane; a restart or crash ends every
  terminal thread the same way. Nothing reopens or restores one: the user
  opens a new terminal. A chat thread's drawer terminals are only tabs; a
  dead one is removed and the drawer collapses with the last. Restoring
  terminals across a restart would be a separate feature
  (`internal/app/app_terminal_threads.go`).
- Companion panes belong to their thread, per client. A pane leaving a
  thread (switching, closing, starting a draft) hides the thread's
  companions, and the next pane to show that thread reopens them where they
  were: order, widths, an agent pane's scope, a side chat's conversation.
  Closing a companion forgets it; deleting or archiving the thread forgets
  all of them and deletes a hidden side chat. Plan, review and agent survive
  a restart like the layout; take-control, side chats and agent-thread
  companions last the session. An agent-thread companion shows a real
  thread an Agents row opened; closing it never deletes the thread.
  Nothing is shared across clients. The browser pane follows its backend
  state instead (`frontend/src/lib/stores/companionStash.ts`).
- Any pane (thread, companion, tool) can be promoted to fill the pane
  area as if it were the only pane, and demoted back to its slot: its
  header's maximize control, a double-click on its title, or
  `alt+shift+enter`. Per client, never persisted; compact ignores it.
  Nothing remounts or reloads: the pane keeps its element, its slot holds
  its place so no other pane moves, and a clip reveal of about 180 ms
  (none under reduced motion) animates both ways. The strip does not
  scroll under a promoted pane. Focusing or revealing another pane, or
  starting a drag that places a pane, demotes first, so the pane asked for
  is always shown; closing the promoted pane ends the promotion. Escape
  does not demote: in a thread pane it interrupts a turn.
- Thread groups, pins, and auto-pin rulings: `docs/specs/sidebar-thread-groups.md`
  and `internal/store/AGENTS.md`. Re-pin-to-bump is deliberately dead.
- Assistants (standing agents) are records with a name, a home and one
  current thread, created by New Assistant or an assistant's
  `thread_new_assistant` and never promoted; promotion and demotion are
  gone. New Assistant picks the provider, model and effort in its
  dialog, seeded with a new thread's defaults. New Thread, Same
  Assistant opens an ordinary new thread on a new thread's defaults,
  where the person picks the model and types the first message; the
  assistant moves there at that first send and carries loops, watches,
  reminders, requests and workers to it, and the handoff block rides
  with that message to the provider only, never shown (ruling
  2026-11-28). The name is the current
  thread's title, unique per computer case-insensitively; a clash
  across paired computers shows `<name>-<computer>`, display only.
  Deleting the current thread deletes the assistant and its home, after
  one confirm naming the folder; a home outside
  `<config>/agents/<agent-id>` refuses the delete. Deleting a past thread
  touches neither. An assistant stays on its computer: its current
  thread is copied to another computer, never moved, and the copy is an
  ordinary thread (ruling 2026-10-21). The retention sweep never removes
  an assistant's current or past threads. A session the provider cleaned
  up moves the assistant to a new thread on its own, its opening block
  naming the previous thread (ruling 2026-10-15,
  [standing agents](specs/standing-agents.md) rulings 22 to 28,
  "Retention" and "Session loss").
- Turning assistants off pauses and hides them; it never deletes. Every assistant, thread, home, memory folder, wake
  registration and draft stays as it was, and turning them on resumes
  each loop and watch, serving the fires it missed once with their
  count. The setting is the computer's: its assistants are shown and
  running, or hidden and paused, in every window, by that computer's
  setting alone, and Settings changes the computer its picker shows
  ([standing agents](specs/standing-agents.md), "Turning assistants off").
- Multi-agent discussions are removed. No thread nests under another in
  the sidebar; a thread renders flat under its project or group, and a
  spawned thread is its spawner's worker with no row unless placed
  ([standing agents](specs/standing-agents.md) rulings 15 and 36).
- Agent rows and groups (ruling 2026-10-16,
  [standing agents](specs/standing-agents.md) rulings 4, 5 and 30 to
  35): a spawned thread's answer to its spawner, an error included,
  marks it read unless it is pinned; archive is the only done state
  (the done fold went with nesting, ruling 2026-11-14); a group shows
  the project's preview limit of members, pinned members exempt; a
  collapsed group shows its members' bubbled dot, replacing the
  2026-09-02 rule that a collapsed group renders none of it; every
  show-more footer (project, group) and a collapsed project's dot rank
  their hidden rows the same way, so an unread one lights it; running
  sorts above unread inside a container. Mark All Read on a group marks
  every member in one call. An assistant is one row holding nothing
  (ruling 2026-11-14).
- Owned workers (ruling 2026-11-14, amending 2026-10-17,
  [standing agents](specs/standing-agents.md) ruling 36): a thread any
  thread spawns is owned by its spawner, with no sidebar row and no
  completion notification of its own, unless placed standalone or in a
  group; the spawner or the user moves it either way later. Archiving a
  thread archives its owned workers, and deleting it deletes them, down
  the lineage (ruling 2026-11-16); a worker with a sidebar row is the
  person's and stays. A delete is one backend operation over the whole
  family: anything under the thread that refuses refuses it, with
  nothing stopped or deleted; a family another delete holds is refused.
  A delete that went ahead never rolls back: what fails after it stays
  committed and hidden, and deleting again or the next boot finishes
  it. Threads selected together are one delete per computer. Placement
  is organization only: the spawn record, the reply path and the read
  mark on an answer do not change. An assistant row never joins a group.
- The sidebar row is the only thing that changes whose a spawned thread
  is (owner ruling 2026-11-19,
  [owned workers](specs/standing-agents.md#owned-workers)). An owned
  worker is its spawner's sub-agent in every run: a message the person or
  another thread sends it is a nudge, whose work is one run of the
  spawner's row, holds the spawner and delivers it nothing at its end; its
  prompts go to the spawner whoever started the run, and one the spawner
  cannot take now waits for it, never for the person. A worker with a
  sidebar row is the spawner's only in a run the spawner started. Each
  rule applies as the placement stands when the thing happens.
- Ownership crosses paired computers (owner rulings 2026-11-17,
  [standing agents](specs/standing-agents.md#owned-workers)): a worker a
  thread spawns on another computer is owned there through the receipt's
  link, with no sidebar row in any window. Its prompts go to the spawner,
  pulled by the spawner's computer, by the rule of a local worker's (the
  sidebar row decides it): in every run while the link owns it, and with
  a sidebar row in a run the spawner started. The
  spawner's computer owes it the spawner's archive and delete, and that
  computer admits them through its own archive and delete. An archive or
  delete that computer refuses or cannot receive stands here, is named as
  pending there and is retried; an older computer is named once. No new
  indicator is drawn: "on <computer>" is the only mark, and a window not
  attached to that computer cannot open or place the worker.
- Deleting a thread never removes a worktree (owner ruling 2026-11-17):
  no delete removes, checks or is refused by a worktree, whatever work it
  holds or whoever else is on it. The worktree stays for Remove Worktree.
- Thread content search matches title, workspace path, branch, and (while
  issue trackers are enabled) linked ticket key and title. Searching
  message text server-side (t3-code does) is undecided, not rejected.
- A fork is a snapshot of its source at the cut. Nothing the source does
  afterwards (continuing, reverting, being deleted or moved) changes what
  the fork shows, so a fork is never told about its source's writes. A
  provider report that arrives for the source after the fork was made is
  the source's fact: the source records it and the fork keeps the row as
  it was. A
  deleted source's history stays, hidden, until the last fork that shows
  it is deleted. A fork taken while its source is still running a turn
  owns that turn as it stands. The fork's timeline holds no origin row;
  the thread row records where it came from
  ([pointer forks](architecture/sqlite-store.md#pointer-forks)).
- A tag is picked like a branch: in place, as a new worktree, or as the base
  of a new branch. Picking a tag checks out the tag itself, which leaves the
  workspace on no branch; no branch is made for it. The workspace then reads
  the tag's name, or "detached at" the short commit once HEAD is at no tag,
  never "No branch". There, Push gives way to "Create branch from here", and
  removing a worktree counts commits no branch holds as unsaved work.
- The branch picker has no tags section. With no search text, tags not
  recently picked follow every branch; while searching, branches and tags
  share the branch order (default branch, recent picks, newest first). Tags
  are rare, so they never take list space from branches.
- Tags are never force-fetched or pruned automatically. "Refresh tags from
  origin", the last row of the picker's list, force-fetches them without
  pruning when clicked: a forced fetch replaces a local tag of the same name,
  and an unforced one stores no tags at all once any tag has moved upstream.
- Workflows take branches only: a run merges its work back into its base.
- The desktop sidebar shows its rail when the window cannot hold the
  sidebar's floor at the current Interface scale beside one pane at the
  minimum pane width, exactly where the pane strip would start to scroll
  (owner ruling 2026-12-11). This auto-collapse is never saved. Expanding
  while narrow pins the sidebar open and saves it expanded; collapsing while
  narrow only drops the pin, so widening the window restores the sidebar.
  The rule is `isSidebarNarrow` in `frontend/src/lib/stores/sidebarLayout.svelte.ts`.
- The rail is a column of icons to work from: the toggle, a pinned Assistants
  tile above a short divider when Assistants are enabled, a scrollable list of
  project tiles, and the tools, Search and Settings below a short divider.
  Active presence uses a left-edge accent pill for the focused pane and a short
  muted tick for projects open in another pane; each tile splits signals into a
  top-right waiting-on-you count (including blocked workers) and a bottom-right
  activity dot over everything else.
  Hovering a project or Assistants tile opens its scoped peek detached beside
  the rail after a short dwell (and switches between tiles with a shorter
  dwell), and leaving both the tile and the card closes it after a short grace
  unless held by focus, a menu, a dialog or a drag; clicking a tile opens or
  promotes it pinned until dismissed (2026-12-30, replacing click-only of
  2026-12-29). Resting on the toggle, tools, Search or Settings shows tooltips
  and opens nothing. A tile opens its project, or the assistants, shown open
  without writing its fold.
  Search, from the rail or by its chord, lays the whole sidebar over the
  panes with the search focused instead of expanding the sidebar for good.
  No peek moves the panes or saves anything. In rail mode, `Alt+J`/`Alt+K`
  step between rail tiles in their shown order, `Alt+0` toggles the Assistants
  peek and `Alt+1`–`Alt+9` toggle the visible rail projects in order (yielding
  to focused terminals via `!terminalFocus`, with `0`–`9` hints on a deliberate
  Option/Alt hold), `Mod+J`/`Mod+K` step the row cursor inside a peek without
  expanding the sidebar (crossing to the next tile with rows at either edge,
  and stepping in place inside a full peek; 2026-12-31, replacing the earlier
  rule that cursor stepping docked the sidebar), `↑`/`↓`/`Enter` drive the
  cursor while a scoped peek holds focus, and `Alt+A` cycles reachable threads
  waiting on you (including blocked workers) before unread completions.
  `Alt+J`, `Alt+K` and `Alt+A` escape a focused terminal alongside
  `Alt+H`/`Alt+L`. The docked sidebar and the peek are one body, so a dialog
  the sidebar opened survives the window crossing the collapse width either
  way: narrowing under it shows it as a peek.
- On desktop the sidebar's search is a button until it is used. Its field
  shows while it has focus and for as long as it filters the list; what has
  no field, the rail and a tile's peek, is never filtered. Compact always
  shows the field.
- A project with no icon chosen shows a monogram of its name in a color
  taken from the name (`frontend/src/lib/utils/projectMonogram.ts`), or from
  its disambiguating `prefix/name` when same-named project twins are listed
  together so their marks stay distinct. It is not a chosen icon, so the chat
  header still shows such a project's name.

## Subagents and background work

- Rulings: `docs/specs/agent-visibility.md`. In short: the launch row is
  unchanged except the open-pane door and the indicator rule below; every
  detached execution gets one card at its completion; the card body is an
  allowlist; approvals show only in the composer, never as a card or tray
  pill.
- Rows above the write head never change on screen (ruling 2026-09-25). The
  one exception: a Claude background launch row's `backgrounded` indicator
  turns off once, when the launch settles as its stored
  `live_background_active` bit records, and never turns on again; its box
  stays, so nothing on the row moves; a parked
  stop does not settle it, and a later run is a new row with its own
  indicator. Nothing else on an older row reads live state. A revert that
  removes an agent's result leaves its launch with no result card; the
  store owns that case. Every Claude agent card is the agent as of the stop
  it sits at: the numbers reported there, the duration from the launch to
  that stop, and every row up to it. A Codex card keeps its execution: its
  saved bounds, or without them the rows since the previous completion.
  Card headers and the tray show tools and tokens, never a row count. See
  [immutable agent history](specs/agent-visibility.md#immutable-agent-history)
  and [agent runs and stops](specs/agent-visibility.md#agent-runs-and-stops).
- A Codex child's answer is a normal message; never a special final-answer
  block. Its token figure is the child's cumulative spend
  (`childAgentTokenSpend`); Claude's `task_progress` total is latest input
  plus cumulative output by the CLI's own construction, so the two agree
  until a compaction.
- A finished background task's launch row keeps its launch state; the
  completion sibling carries everything about the execution: terminal
  result, final tool and token counts, descendant count and the answer
  preview that is the card's collapsed line. This holds for Claude and
  Codex alike (ruling 2026-09-10). See
  [Tool, task and turn lifecycle](architecture/turn-lifecycle.md).
- Completion never reads or replays an agent's sidechain transcript
  (ruling 2026-09-23). An agent's rows come from the live stream and the
  session mirror; `transcript_mirror_degraded` is the only degraded
  behavior. The completion preview is the report in the notification
  `summary`, written with the card; a later notification of the same stop
  can give an answerless card its report but never replaces or clears one
  (ruling 2026-09-25). A command's `output_file` is still read into the
  bounded `command_output` payload, and followed live in the tray while
  the command runs: the app tails the file itself, never through the
  CLI's `TaskOutput`.
- Monitor idle-wake: the CLI writes `<task-notification>` to the
  transcript only. A transcript-tail backfill was proposed and declined.
- A Claude Stop kills every running or parked background agent, from any
  turn, with the shells it owns. Stop therefore asks for confirmation
  while such an agent is live, and the backend refuses it until
  confirmed (ruling 2026-09-24). The app asks through one
  dialog at the root (`BackgroundKillConfirmationHost.svelte`) that names
  the agents; declining stops nothing, and the sent message stays either
  way. Agent thread requests, their cancels and workflow takeovers are
  not gated. Wire facts:
  [claude-wire.md §Background task ownership](references/claude-wire.md#background-task-ownership).
- Work the Claude CLI starts on its own (a background-task wake, a
  scheduled wakeup, a peer session's message) is a turn of its own, with
  its own timer and Stop and no user row; the completion notice that woke
  it stays above it. A scheduled prompt is the exception: the turn opens
  with it as a row badged Scheduled. `/effort`, `/fast` and `/rename` open no turn. A
  turn ends when the model's message ends, so a thread waiting on a
  running `local_agent` is idle; it runs again only if the model
  continues that turn (ruling 2026-10-24).
  Mechanism:
  [turn-lifecycle.md §Rounds and turns](architecture/turn-lifecycle.md#rounds-and-turns).
- A forked skill is an awaited agent with a different label. Its card has
  no Stop and no background action; its agent pane's Stop ends the fork
  alone (the main turn goes on after a fork the model launched, and a
  typed command's turn ends with its fork); the turn's Stop ends
  everything (ruling 2026-10-14). The CLI refuses to background a fork
  ([claude-wire.md §E9](references/claude-wire.md#e9-forked-skill-skill-tool-context-fork)).
- Pre-existing dangling Codex child rows in old fork threads are left inert
  on purpose (`internal/store/AGENTS.md`).
- A standing agent's home: the app reads `instructions.md` and the facts
  in `memory/` from it and prescribes nothing else
  ([agent home contents](specs/standing-agents.md#agent-home-contents)).
  The app ships no skills; what an agent needs to keep memory arrives with
  its memory (ruling 2026-10-21). A file that cannot be read is a warning
  row on the thread, not a failed start. A standing agent is named with its role line on the footers it
  sends and on the wakes of its replies, on either computer: a thread on
  another computer behaves as a local one does.
- An assistant's session block depends on its record alone, so a home
  file edit keeps the provider's prompt cache. Memory reaches the model
  whole through a SessionStart hook at a start and at each compaction,
  never at a resume, which would stack another copy per resume (ruling
  2026-10-18), and an edit reaches a running thread with its next
  prompt: a UserPromptSubmit hook delivers only what changed since that
  session last received its memory, from the session's own record,
  nothing when nothing did, with no version control and no state shared
  between sessions. Nothing is cut: a delivery past what a provider
  shows the model whole opens with its size, the agent reads the file
  the provider saved, and the assistant is warned (rulings 2026-10-21).
  The app builds each memory index from the facts' frontmatter, so no
  agent keeps one (ruling 2026-10-21). A fact follows an event and names
  its evidence, the user's words or a check; what an agent only judged
  worth remembering is not saved, and a fact whose source is neither
  form is left out of the index (ruling 2026-11-18). On Codex the thread's config
  trusts only the hook commands it registers. A delivery that did not
  arrive is a non-fatal error row, not a failed turn
  ([memory](specs/memory.md#delivery)). agy has neither hook event: its
  PreInvocation hook delivers the same parts before each model call, and
  takes a delivery as received only once the conversation's history holds
  it; a compaction checkpoint since the last delivery sends the parts
  whole again. Its system prompt carries no memory
  ([memory](specs/memory.md#agy)).
- Assistants live above projects: an assistant serves projects it is
  assigned, runs in its home, keeps helpers to its own work under it
  and puts project work in the project; deleting it deletes what lives
  under it, and removing a project only unassigns it
  ([standing agents](specs/standing-agents.md) rulings 37 to 40).
- Messages between agents are not the person's messages (ruling
  2026-10-13). A thread tool's spawn prompt, request or question, the
  answer that comes back, a loop, watch, outside send or worker wake, a
  remote job's completion, a workflow run's wake, and a provider's own
  agent message stay user-role on the wire and
  `user_text` rows in the store, and render as a folded agent row naming
  the sender, never as the user bubble; their footer is shown as facts,
  never raw. Such a row is the thread tools' traffic and an activity-run
  member as a tool row is, wherever it lands, alone a run of one; the
  person's messages end a run (ruling 2026-11-19). They are not navigator ticks, composer recall or send-queue
  preview entries, and the thread tools label them `agent` with their
  sender. A Claude join holding the person's composer message stays the
  person's, and so do a workflow phase prompt, which is a phase thread's
  only user message, and the messages the person starts from a button
  (answers, review comments, triage and PR discussion). A person's Stop
  on a turn a request started reaches the sender as the person's Stop,
  never as a restart (ruling 2026-10-14). On the wire every such message opens with a line naming
  its sender and closes with an end mark, and the person's own messages
  are the only turns without them (ruling 2026-10-21). Mechanism:
  [how agent messages appear](specs/agent-thread-tools.md#how-agent-messages-appear).
- A turn a loop, a watch or a one-shot reminder started ends like any
  turn: Completed, the thread unread, and its row moved at the turn's
  end. Two narrow rules remain, in every thread: such a turn's start
  withdraws no notification the user has not read, and the wake's own row
  does not move the thread. The only quiet
  turn is a posts turn its main agent ended with `<ao:quiet/>`, which
  leaves its thread read and in place and notifies nothing. An assistant
  reaches the user only with the text it writes between `<ao:post>` and
  `</ao:post>`, which streams as any reply does and needs no tool; a
  post's `needs` raises the flag, whose kind and reason (the post's first line) show on the row
  until the user reads the thread, and the raise notifies once, saying
  the kind, never the reason. `thread_attention` is retired
  ([standing agents](specs/standing-agents.md) rulings 9 and 41,
  [attention](specs/standing-agents.md#attention)).
- A watch that keeps failing notifies the person once per failure
  episode, at once when its process cannot start and otherwise at a
  failed run five minutes after the episode's first, and its next clean
  run withdraws it; it never wakes the agent and adds no retry. The
  assistant instructions say an assistant works only on what the user
  asked for or granted, that workers implement project changes, that a
  worker's evidence is checked before work is reported done, that
  investigations are delegated because the assistant's thread
  accumulates what it reads (owner ruling 2026-12-09,
  [session block](specs/standing-agents.md#agent-home-contents)), that
  its home stays small, and that the opening settles the role, the
  active priority and the boundaries. An Instructions action on the assistant is declined
  for now (owner ruling 2026-11-17,
  [wake supervisor](specs/standing-agents.md#wake-supervisor)).
- A workflow run's Pause keeps its members' sessions and Pause and End
  Sessions ends them; the Agents row's Stop on a spawned thread is a
  rest, not one of these
  ([workflow pause and end sessions](specs/standing-agents.md#workflow-pause-and-end-sessions)).
- Requests to other threads and agent messages queued for a thread list
  in the activity rail's Agents segment, apart from Background, with a
  user Stop that keeps the caller's wake armed and brings a spawned
  thread to rest on any computer: its session and everything it waits on
  or started end, a workflow run that reports to it is paused with its
  members' sessions ended and stays resumable, and it stays where it was
  ([at rest](specs/standing-agents.md#at-rest)); settled ones page under Past;
  incoming agent messages list there instead of the composer's queue
  (standing agents
  rulings 20 and 21,
  [Agents segment](specs/standing-agents.md#agents-segment)).

## Providers and accounts

- Model, effort and fast-mode selections trust previously observed capabilities
  and remembered choices. Catalog expiry never blocks a selection. A refresh
  warns only when a probed or live catalog withdraws a part of the selection
  the previous probed or live catalog listed; the shipped list is a placeholder
  and never warns. Warnings are advisory toasts; keep the selection and allow
  sending. Provider rejections remain timeline errors without a duplicate toast.
  The Claude catalog learned by an account probe is persisted per account and
  seeded at boot while the binary is unchanged (`internal/claudemodels/AGENTS.md`).
  Claude fast mode is the exception: only the CLI's report states it, so it is
  offered only on a model a report marks fast. Once a report exists, a saved
  fast flag on any other model is cleared before launch; before one, it stands.

- AO never calls Codex `thread/queue/add`; a mid-turn send is `turn/steer`
  (`internal/provider/codex/AGENTS.md`).
- Rollback refuses on an unpurgeable Codex queue.
- Cross-session OFF always writes `crossSessionInbound:"refuse"`, overruling
  the user's own `~/.claude/settings.json` accept. Per-thread gating for
  full-access threads is not built (global only).
- Sharing `~/.claude` between AO, terminal `claude`, and Claude Code is the
  designed mode; never "fix" it with per-account `CLAUDE_CONFIG_DIR`
  (`internal/provideraccounts/AGENTS.md` has the case table).
- The retention window lengthens Claude Code's own transcript cleanup for
  the Claude processes AO starts and never shortens it: the
  `cleanupPeriodDays` override is sent only when the window is longer than
  the period the process resolves from `~/.claude/settings.json` and its
  workspace's `.claude/settings.json` and `settings.local.json`, and
  disabled cleanup sends the cap. AO does not write those files; the storage
  settings page names the value to set for `claude` run outside AO. Codex
  keeps its sessions indefinitely and AO leaves them.
- A model that exists only as probe enrichment (`claude-fable-5-1`) is not
  added to the hand catalog; the point of enrichment is that a new model
  needs no release (see `internal/claudemodels/AGENTS.md`). The exception is
  a model whose context windows the nearest catalog family gets wrong, since
  the CLI reports none (`claude-haiku-5-5`, 1M against Haiku 4.5's 200k).
- Model pickers offer what the provider's latest model list offers, plus any
  model a thread ran in the last week, and start new threads on the
  provider's own default. Before the first answer they offer the shipped
  list. Rows the list omits stay for capability lookup, so threads already on
  them keep running; a model the provider truly withdrew fails in the
  timeline (ruling 2026-10-15).
- Context windows and auto-compaction inherit the provider configuration by
  default. Each can be overridden independently for a provider, a model
  or one thread, with the narrower choice taking precedence. Extended
  follows the maximum reported for the selected model.
- Model inputs are full model IDs. AO keeps no alias table: a Claude alias
  (`opus`, `sonnet`) is refused as input with the offered IDs, and a Codex
  slug is passed as written for Codex to judge. An alias the CLI reports back
  is read only through its own model list (`internal/provider/AGENTS.md`).
  An agent profile's model and `thread_spawn` `model` also accept a family
  named without a version (`claude-opus`, `gpt-sol`), which runs the newest
  model of it the target computer lists, by a version rule AO states per
  provider; a slug the computer offers as written is that model (ruling
  2026-11-21). The seeded profiles name families, and text generation
  with no model set runs the newest of its default family (`claude-haiku`,
  `gpt-luna`) the computer lists. On Claude that list is the CLI's report
  for the account in use, live or restored for it; the list another account
  on the binary reported does not count. Text generation waits for it as long
  as the account probe that makes it may take (`claude.DefaultProbeTimeout`),
  then fails saying Claude has not reported its models, and the other
  provider is tried.
- A sign-in in Agent Overflow never switches accounts: it renews the saved
  account its login belongs to or adds a new one at the bottom. Only the
  first account on a machine becomes active by signing in. Saved accounts
  stay in the order the user drags them into; being active does not move a
  card.
- The composer shows one usage meter per duration the account has a
  provider-wide limit of, so a plan without a 5h window has no 5h ring. An
  account with no such limit yet shows the weekly meter alone. A scoped limit
  of the same duration (a per-model weekly quota) is the meter's inner ring,
  colored by its own threshold; with several, the most-used one. The
  provider-wide limit keeps the outer ring so a scoped quota never reads as
  the account being exhausted.
- Account auto-switch ([spec](specs/account-auto-switch.md)): every saved
  account is in the pool until its Auto-switch checkbox is cleared, with no
  master switch.
  It changes the one provider-wide selection, never per thread and never
  through a proxy. The selected account holds until a limit trigger (5-hour or
  weekly threshold, exhaustion, or refusal) says it can no longer serve the
  active models; pool order only picks the target when switching. Continue
  after a usage limit is off by default, kept in memory only, and never sent
  to a workflow-owned or hidden thread; a workflow run parked on a usage limit
  stays parked until resumed.
- Claude usage meters read only `/api/oauth/usage`. The stdio
  `rate_limit_event` (including 2.1.257 `unifiedWindows`) is not a quota
  source: it names no account, and responses to requests sent before an
  account switch land after it.
- Binary upgrades under a running app: per-thread restart button, never an
  auto-recycle of sessions; no version ranking or auto-default.
- Provider CLI updates (`internal/providerupdate`): the app never updates
  a provider CLI on its own. It offers an update only when the version the
  provider's own updater would install is newer than the installed one,
  because `claude update` on the stable channel installs an older
  version; it runs that updater and nothing of its own. A Codex install
  that npm, Homebrew or the Codex installer does not own has no updater,
  so its check fails saying so and nothing is offered. A provider whose
  update command could not be stopped is refused further runs until the
  app restarts. One toast per provider version per client, a dot on the
  provider's settings entry, and nothing in the sidebar footer.
- Session import (`internal/sessionimport/AGENTS.md`): one AO thread per
  Claude leaf; dedup mandatory; non-active branches materialize lazily at
  first send; no "imported" badge; no auto-sync; an imported historic model
  never becomes the composer default.
- If Claude Code treats a queued batch as one message, AO does too, including
  on revert: a flush drain of N>=2 messages for a headless Claude session is
  dispatched as one envelope and recorded as one row carrying every member's
  send id, and a batch the CLI merged across separate AO drains is folded into
  one row when the survivor's echo proves the merge (`claude-wire.md`
  §Queued-message consumption, boundary-drain merge). The fold requires an
  exact block-sequence decomposition; an echo that differs any other way is
  logged and left alone rather than guessed at.
- A Claude rollback whose stamped provider uuid is missing from a transcript
  that continues past it FAILS loudly instead of falling back to the ordinal
  walk; only a transcript ending before that turn is recoverable by cloning.
- The app guide appended to Claude, claude-tui and Codex sessions is on by
  default and user-toggleable, spawn-only, names only the app's tool servers
  that are on for the session, and is never added to a workflow-mode thread
  (phases and units; `docs/specs/prompt-tool-overrides.md` §App guide).
- Claude and claude-tui always pass `--system-prompt-snapshot off` on a binary
  known to be 2.1.267 or newer, guide or not, so a resume runs the current
  prompt; the default body is stable across resumes of one build, so the
  prompt cache is unaffected (same spec §Claude prompt snapshot).
- System prompt override text lives only in its file under
  `<configDir>/prompts`, which the user or an agent edits; Settings has no
  text editor and its row holds id, enabled and models (decided with the user
  2026-10-11, text-only-in-file ruling 2026-10-14; same spec §Prompt files).
- A prompt change never applies to a running session: no live swap and no
  automatic restart. It applies at the thread's next session start. Each live
  thread whose next start would use a different prompt shows a dismissible
  "system prompt changed" banner with Restart; a later change shows it again,
  and a restart or the session's death withdraws it. The stale-binary banner
  is dismissible the same way (2026-10-14; same spec §Reconcile semantics).
- When Claude Code leaves auto on a model without auto mode, the thread's
  runtime mode follows what the CLI runs, with a warning notice. No other
  mode the CLI moves to on its own changes the thread's access. Switching
  back to a model whose remembered settings carry Auto restores Auto with a
  notice of its own (rulings 2026-10-15 and 2026-10-16; `claude-wire.md`
  §system/status).
- Claude offers no thinking-off setting: current models reject disabled
  thinking and the CLI runs adaptive thinking instead (ruling 2026-10-15).
- Cursor as a provider: `docs/specs/cursor-provider.md`.

## Workflows

Decisions D1..D79 are in `docs/specs/workflows-system-decisions.md`. Rulings
and anti-changes that live only here:

- claude-tui hosts `ao-workflow-tools`; thread tools there are a separate
  decision ([agent workflow tools](specs/agent-workflow-tools.md), D77).
- Mid-turn correction of a running phase is `run_steer` (D79): one
  instruction into the live turn, reported per target, on Codex and
  Antigravity. Claude phases are not steered, because Claude Code can run
  the input as a new turn after the phase's envelope. A steer never settles
  a gate or question, and its row exists only once the provider confirms it.
- Workflows keep no clock. A scheduled or triggered run is started by a
  standing agent whose loop or watch wakes it
  ([standing agents](specs/standing-agents.md) ruling 13, D76).
- Maximum autonomy with full authoring flexibility; intervene only when
  there is no good way to proceed. Free-running default, notify-not-gate at
  wave boundaries, soft-stop is the brake.
- No spend-based self-repair allowance ("if I worried about costs I'd set
  budgets"). Park only for environmental issues or structurally impossible
  or ambiguous asks. Quality first, efficiency second.
- Normal thread and chat behavior never changes to protect workflows. A
  workflow-special account path was built and fully unwound; protection is
  the bounded start plus honest failure reporting.
- AO never auto-commits (prompt-side responsibility) and never pushes during
  a run (only the manual item-PR verb). Direct prompt units may declare
  custom `resources:`.
- Deliberately not built: series or campaign primitive (derived ordinal
  suffices); standing supervisor phase (born cold fails); writable budget;
  arithmetic in predicates; script-based definitions; native fan-out unit
  outputs to later phases (join is the contract; jq through the join);
  engine-computed checkpoint parity; failed-unit null-filter stays a human
  verb; `capabilities:` / `mcp:` on Phase left unrefused until they have a
  runtime consumer.
- Dismissed from the orc investigation: initiative-to-task hierarchy,
  weight classification, auto/ai/human/skip gates, strictness profiles,
  heavy knowledge infrastructure, Ralph loop, bench harness, token pools,
  team mode, rewind, retry_map.

## Remote access, browser pane, phone

- `docs/specs/remote-access.md` §18 carries the rulings. Never re-propose
  public exposure of the personal backend (no tunnel, no public session
  class); release signing is cut (sha256 sidecar over HTTPS is the trust
  line).
- A Windows/WSL release without remote access ships for company machines
  (`noremote` tag). Remote features cannot be turned on in it; everything
  else, including history, is unchanged. It updates only to that build, from
  a private GitLab project through the user's `glab` login, with no stored
  token. It does not clean up remote state, since its users have none.
  `docs/architecture/noremote-build.md`.
- Repository identity exists only for GitHub and GitLab checkouts. A Git
  repository with no origin or another forge's origin is a plain folder:
  no identity warning on its project, and on another computer it becomes
  its own project ([project identity](specs/remote-access.md#7d-project-identity)).
- Cross-device advisory toasts are not worth fixing; only sticky
  misattributed banners get connection attribution.
- Each desktop shows browser pages in its own native engine. A remote
  preview opens independently of the agent's browser state. Focused
  desktop threads may automatically open generated HTML and shared dev
  servers. Other websites require a click. Phones always wait for a tap.
  See [Embedded browser](specs/embedded-browser.md).
- A paired computer or device with full access changes another computer's
  settings, provider environment, MCP switches and version as if at it. Ask for
  a passkey or presence only for what lets somebody new in: pairing, passkeys,
  network exposure and push keys.
- A page works in AO as it does in any browser, on this computer or another,
  whether a person or an agent opened it: its scripts run, it loads from the
  network, and its links lead anywhere. A file the person opens is not bound to
  the project. Restrict a page only against a third party's reach, never
  because an agent opened it.
- Clipboard file paste for Teams
  is impossible (Teams refuses every pasted file object); the toolbar button
  is "Show in folder".
- A browser page fills the pane at 1:1 and reflows with it, like a tab in
  any browser. A fixed page size is an explicit `browser_viewport set`,
  never a default the pane scales down.
- Browser tabs are the backend's state, never invented by the client: a new
  tab shows as opening, a failed one the user opened stays with its error,
  and a closed one leaves at once while the engine finishes in the
  background. A failure of that teardown is shown, never only logged. A new
  tab the user opened focuses the address bar; an agent's never takes focus.
  A tab whose page process died stays, failed with the reason, until the
  user reloads it at its address; selecting it does not reload it. A tab
  marks the time an agent tool works on its page, and the user's own
  actions on that page are never blocked. A tab the user closed can be
  reopened at its place for the life of the app (the last 10 per thread);
  an agent's close is not reopenable. Clearing site
  data, a jar switch or the thread's deletion forgets them, and a private
  jar keeps none. `docs/architecture/browser-tools.md`.
- The browser pane's chrome behaves like a desktop browser's (tab sizing,
  select-all address, stop, the usual chords while the pane is focused). A
  Windows or `\\wsl` path typed into it opens the file it names or fails
  naming the path, never a web search; a file can also be picked from the
  workspace without knowing its path.
- The browser's address suggests only from this thread: its open tabs, its
  dev servers and the addresses its pages recently opened. No network
  suggestions or search queries while typing, and no inline completion: the
  typed text is the user's until a row is chosen. Recent addresses are kept
  in memory only, never for a private jar, and are forgotten by a jar
  switch, Clear site data, turning the browser off and closing the thread.
- Each thread's browser chooses its cookie jar: this worktree (default),
  the whole project, this browser only, or private. A jar shares sign-ins
  and site data only; file and navigation permissions and finished
  downloads stay with the thread's workspace, and a popup keeps its opener's. A
  private jar is never part of a persistent profile and is discarded when
  its last tab closes. Switching with tabs open asks first, then suspends
  the tabs into the new jar, where they load again when used; page state is
  not carried over. Agents read the jar but cannot change it.
  `docs/architecture/browser-tools.md`.
- A file downloaded in the browser pane is visible to the user: a downloads
  button in the address row shows running downloads' progress in steps and
  lists the thread's downloads with cancel, Show in folder, and open in a
  tab for a type a tab shows. A finished download is announced once with
  Show in folder, a failed one with its reason. Clearing the list deletes
  no file. Downloads never open with the system's default app.
- A pane download goes to the Downloads folder of the machine that runs the
  page's engine, as in any browser there; there is no setting.
  AO applies no quota, cap or pruning there and deletes or replaces no
  file it did not put there; an engine in AO's process downloads into AO's
  private staging folder inside Downloads and AO moves the finished file
  beside it without copying or replacing. A missing
  Downloads folder is created; one that cannot be created or written fails
  the download with its reason rather than falling back.
  Headless Chromium in serve mode alone keeps AO's artifact directories,
  quotas, caps and pruning. An agent may open a finished download of its
  workspace's, never the folder around it. On WebView2 the mark of the web
  stays. A popup is a tab on every engine, so its downloads are listed like
  any other, and one that never becomes a tab leaves them in its nearest
  opener's tab; the download dialog WebView2 opens by itself for a popup whose
  first navigation is a download is closed as it opens.
  `docs/architecture/browser-tools.md`.
- Every thread/workspace event reaches any client with visibility; channel
  audience is by data class, loopback-only is for host directives only. A
  mutation that persists without emitting is a bug.
- Error detail is not redacted by origin (2026-10-08). A paired session that
  may call a method receives its full error text and wrap chain, and a
  session granted `threads:operate` may read the backend log lines behind a
  failure: that grant already lets it run an agent on the machine. Panic
  values stay in the log. `docs/architecture/transport.md#rpc-failures`.
- Agent thread tools are admitted in every runtime mode on both providers
  with no per-call prompt (`docs/specs/agent-thread-tools.md`, Availability
  and permissions). `ao-browser-tools` and `ao-remote-tools` stay denied in
  read-only sessions: both act outside the thread, and read-only is the
  mode for unattended work.
- Agent profiles (2026-11-16): the person's roster of named agents, each
  with a use-for line, is how a thread picks another agent. A spawn
  still inherits by default. The guide names every profile whose
  provider this computer offers and checks no model, because it is fixed
  when the session starts; `thread_options` and the spawn check the model
  and refuse with the reason. Use-for lines and choosing notes are in
  `thread_options`, paid for only by a thread that is choosing. A
  profile, note or listing never points at a provider the computer does
  not run: availability is the provider switch plus a binary that
  resolves, and notes that need both families are conditional notes the
  person can edit. The seeds are the owner's, ordered by tier within
  each family, with the comparison across families in a note shown only
  when both run; an edited roster is never replaced. One resolver
  decides what a profile runs with for the listing, the settings page
  and the spawn, so a profile is listed only when it runs as listed.
  `docs/specs/agent-thread-tools.md`, Agent profiles.
- Spawn instructions (2026-11-16): `thread_spawn` `instructions`, after a
  profile's, are appended last to the thread's system prompt for its
  whole life, stored with the thread, on every provider; a provider or
  paired computer that cannot carry them refuses the spawn, and one that
  cannot receive them refuses the transfer, rather than dropping them.
  The spawn row shows them from the spawn's own reply, never from the
  live thread. `docs/specs/agent-thread-tools.md`, Spawn instructions.
- Sub-thread depth is enforced by removing tools, not by refusing calls
  (2026-11-16): a session at the limit (Settings, 1 to 4, default 2) has
  no `thread_spawn` and no native subagents, and its guide says so. The
  tool list is fixed at session start; a spawn that reaches a thread at
  the limit after a change is refused naming it. The level counts
  delegation: an owned worker sits below its spawner and an agent's ask
  copy below its asker. A thread outside an agent's delegation (a
  sidebar row, including a spawn given one; a person's side chat; a
  workflow phase, which its definition and engine bound) starts again
  at 0, and an agent cannot move a thread on its own chain there. The
  level travels with an owned spawn or ask to a paired computer and
  ends when that thread leaves the delegation (grouped, made standalone,
  copied or moved): it counts only while the thread is owned there or
  is the ask copy, so Remove from Sidebar restores it. `docs/specs/agent-thread-tools.md`, Sub-thread
  depth.
- AO tool rows (thread, workflow, browser, remote) present as sentences
  with structured results, never raw JSON (2026-10-13). The header says
  what the call did in a person's words, ids read as names, and the body
  decodes the reply into an outcome, links, facts and folded text; a
  failed call shows its message and code. Text no decoder reads is
  reported as undecoded and shown only on request. `docs/specs/agent-thread-tools.md`,
  How calls surface in the timeline.
- Chat chrome (2026-12-14). Keep the workspace in the header. Desktop
  panes always show the project when present. Fit the pickers beside the
  title in the space before the actions. Keep the branch text and reduce
  the computer and then the worktree to direct icon buttons. Omit a
  worktree label that repeats the branch. Project icons and the choice
  of name or icon in desktop headers belong to the viewing client.
  Phones open all pickers from one button beside
  the title. Opening a phone thread leaves the keyboard closed. A short
  phone viewport shows up to four draft lines. The timeline shows through
  gaps in the activity strip on all layouts and between toolbar controls
  on phones. Pulling down on the timeline
  dismisses the keyboard without discarding the draft. The Android shell
  tracks the finger when the system grants control of the keyboard.
  Send and dictation sit inside the draft. Model, effort, status icons,
  attachments and usage share the row below it. The model picker includes
  thread options.
- Working status stays under the timeline. Keep the same space when idle
  on desktop and phone so the last line stays put when a turn ends.
  Activity controls sit on the right, with a menu that can hide or
  restore each group on this device. Preview Todos
  before pinning. Expanded lists scroll within one resizable section.
  The height is remembered per thread for the session, separately for
  the agent pane. A smaller viewport clamps it temporarily.
- Chat header actions menu (2026-11-19): the drawer terminal, a new
  terminal pane, find in thread, title regeneration and open-in-editor (one
  row per installed editor, the default first) are rows of the Thread
  actions menu at the end of the cluster, on desktop and on the phone. Find
  in thread opens that pane's own find bar (the `find.in-pane` chord's);
  the search across every thread is a row on the phone only, which has no
  chord for it. A desktop row names its command's chord. A draft has no
  title regeneration row, and the phone offers a new terminal pane only
  for a thread in a project, whose sidebar section is its way back to that
  pane. The desktop
  cluster keeps the PR and diff badges, git, and the assistant,
  take-control and browser buttons; the phone keeps the diff badge and the
  assistant button, and its menu also carries review, the PR, take-control
  and git. A regeneration in flight shows a spinner beside the title on
  both layouts. On desktop the title truncates before the project. The
  action cluster stays on the right and wraps only when the pane cannot
  fit both groups.
- Phone menus (2026-09-13): every popover and context menu opens where it
  was tapped, anchored to its control or to the pressed point and clamped
  into the viewport. No bottom-sheet menus; the earlier sheet default is
  reversed.
  `docs/specs/remote-access.md` (6f).
- Phone touch pass (2026-09-13): every action a mouse reveals on hover is
  visible on the phone; shared primitives carry a compact hit size; the
  timeline's nested output boxes have no height cap under compact so a swipe
  never latches inside a tool row; a browser's Back and Android Back run one
  ladder, and a context menu or modal claims the press before anything under
  it; a long press on the terminal no longer pastes, the key row has Paste;
  a remote client sees an inert, labelled control for anything its grants
  refuse, never a live one that fails afterwards. Follow-ups the same day:
  the compact header menu carries Search messages. Pin, multi-select
  and project reorder stay off the phone (hold-only, not offered, not built);
  Settings opens with focus on the card, not the search field; editing a past
  message on the phone happens in the composer's slot with the bubble
  outlined, because the timeline row sits behind the keyboard; a touch tap
  on Send keeps the input focused through the click so a keyboard resize
  cannot swallow the tap. Consuming the compact draft dismisses the keyboard.
- Android hardware biometric step-up key (2026-12-04): the Capacitor Android
  shell satisfies `//ao:stepup` gates using a per-backend Android Keystore EC
  P-256 key (`BiometricKeyPlugin`, hardware backing verified via `KeyInfo`,
  StrongBox preferred with TEE fallback, software-only keys rejected) unlocked
  per signature through `BiometricPrompt.CryptoObject`. API 30+ configures
  `AUTH_BIOMETRIC_STRONG | AUTH_DEVICE_CREDENTIAL` with timeout `0` (Android
  exempts `AUTH_DEVICE_CREDENTIAL` keys from biometric-enrollment invalidation,
  while lock-screen removal invalidates the key); API 26-29 configures validity
  duration `-1` with `BIOMETRIC_STRONG` and `setInvalidatedByBiometricEnrollment(true)`.
  Enrollment is restricted to `DevicePhone` rows (invitations minted as phone
  pairings; browser-class rows are refused), rejects reuse of the device's
  ordinary session EC P-256 key point, stages each candidate durably under an
  isolated alias until confirmed on `FinishDeviceStepUpEnrollment`, and issues
  the same single-use, session-bound `StepUpGrant` via `BeginDeviceStepUp` /
  `FinishDeviceStepUp`. Because the backend does not verify Android hardware
  attestation chains against Google root CAs, confirming a full-access phone
  pairing explicitly discloses that the paired phone may enroll a biometric
  confirmation key for remote protected changes. `LockScreen` remains 100%
  local and offline, and ordinary WebView IndexedDB device-key session proofs
  remain untouched so OTA bundle rollback never breaks session authentication.
- Native OS passkeys deferred (2026-12-04): Android `CredentialManager`
  passkeys and iOS Associated Domains passkeys are deferred because WebAuthn
  native RP binding requires hosting `/.well-known/assetlinks.json` (or
  `apple-app-site-association`) on every relying-party host, which does not
  generalize cleanly to per-machine Tailscale MagicDNS origins. Hardware
  biometric step-up keys solve remote step-up on the Android shell without
  domain verification. A future custom-domain option can add native passkey
  support when operators front their backend with a managed HTTPS domain.

## Review pane

- Icon buttons with hovertext, never text buttons, for thread actions
  (owner preference, stated for the comments overhaul; applies to new
  review chrome).
- The PR title bar reads one fact per line (title; author and state;
  base ← head, conflicts and verdicts; CI with its refresh wrapping among
  the chips) instead of one wrapped meta line; the toolbar keeps the diff's
  own counts and folds whitespace, wrap and split into a view-options
  menu; the file-tree toggle sits with the tree (a thin strip when hidden,
  full width over the diff on compact); the conversation refresh sits on
  the Conversation header. Files auto-collapse only past 5000 rows (or
  lockfiles): a normal source file is never folded by default. The tree's
  filter can hide test files by naming convention, accepting that helpers
  without a test name are missed (ruling 2026-10-19).
- The toolbar's selectors are one dropdown style (the app's menu), and the
  commit picker's trigger is fixed-width content that never clips: `All
  commits`, or the commit's ordinal and short hash once one is picked. The
  subject, author, time and message belong where there is room: one row
  per commit in the menu (with a previous/next stepper in its header), and
  a commit card that leads the diff list and scrolls away with it; in
  `All commits` there is no card. No always-present row for the picked
  commit (a height shift with nothing to show in most states) and no
  toolbar comment tally (ruling 2026-10-20).
- Merge actions have one home: the Merge section that leads the overview
  row (readiness pill, Approve or Unapprove, `Merge ▾`), identical in a
  thread's companion pane and on the Pull requests page. The title bar's
  refs line carries the readiness pill and never an action. Merge has no
  confirmation step (the forge refuses a stale head; gh and glab do not
  confirm either); the button is never disabled, offering auto-merge while
  blocked with "Merge now" greyed and naming what it waits for. The forge's
  events (approved, revoked, merged, closed, draft, ready, auto-merge,
  force push) are rows of the Conversation feed. Pipelines on the page
  default to every status; the review pane's CI line stays the head
  pipeline only (rulings 2026-10-20, `docs/specs/pull-requests.md`).
- Tools (Workflows, Pull requests, later Issues) are pane kinds behind
  one sidebar tools row above Settings: the active tool carries its label,
  the others their icon with hover text; only Workflows carries a count
  (ruling 2026-11-11: no Pull requests count in the sidebar, and the
  page's `Needs you` count follows its project picker). A click
  opens the tool in the focused pane like a thread; ctrl+click opens a new
  pane, so two tools sit side by side with no special case; a drag places
  it in the pane strip like a thread row (2026-11-11). Workflows
  loses its modal. The row's label follows the focused pane when it is a
  tool, else the tool used last (ruling 2026-10-20).
- The Pull requests page never records which PRs the user opened. A row's
  attention comes from the forge's own record of the viewer's activity
  (GitHub's latest review, GitLab's reviewer state and the viewer's notes
  and approvals in its events feed), so it reads the same on every
  computer and in the forge's own UI. The list opens on its stored copy
  and never reads one PR on its own (ruling 2026-10-21,
  `docs/specs/pull-requests.md`).
- PR comments live in the overview: Description (collapsed by default)
  and Conversation (also collapsed by default, and capped short enough
  that the diff stays visible under it), two collapsible sections that head
  the diff list as its first row and scroll off with the diff; once off
  screen the title bar offers peek buttons back to each. No Comments tab
  or separate list (ruling 2026-10-08, superseding the fixed header and
  the rail tab). The Conversation is one chronological feed (newest
  first) of thread cards on a timeline rail, review verdicts and commit
  pushes, mirroring the forge's overview; a card's edge and chip carry
  its state (warning unresolved, success resolved); outdated is a marker
  on either state (dashed edge, "outdated" chip, the line it was written
  at), never a third state: a thread on moved code is still open or
  settled, still counted, stepped and resolvable (ruling 2026-10-19). The
  thread's row on the diff is the same card. A top-level comment is
  NEVER truncated or clamped; only settled threads' replies may fold.
  Reading is protected from updates without hiding them: a card keeps
  its place once shown and never moves or disappears for a remote update
  (a resolve, a reply), and every arrival joins the feed at its
  chronological place on its own, never behind a press. An explicit
  refresh or reload shows everything it read. While the reader is
  scrolled into the feed or has focus in it, the card at the top of the
  viewport holds its position to the pixel and an "N new" chip points
  up at the arrivals, already in the feed; at the top, an arrival simply
  pushes the cards down. "Hide resolved threads" is remembered on the
  computer so it need not be ticked per PR, and hides only what was
  resolved at the last decision point and never a thread the reader is
  using; between decision points the hidden set only shrinks, and a
  review already open takes up a change made elsewhere only at its own
  refresh or reload, so nothing vanishes under the cursor. A thread
  read never removes a card a push brought while it ran. Each section fits its content up to a cap and is
  user-resizable (bottom drag handle, remembered height). Mechanism:
  `frontend/src/lib/components/review/AGENTS.md`.
- Forge attachments referenced by PR/MR bodies and comments (images,
  video, audio and files) render or download in the review pane through
  the user's `gh`/`glab` login, the same access the browser has, on the
  computer that owns the pull request, including media a forge wrote
  inside an HTML wrapper (`<p align="center">`, `<a>`, a table cell, a
  `<details>` body), which PR templates use routinely. Do not
  reintroduce direct third-party `<img>` fetches for private forge
  assets, and do not hide a reference the browser could open.
- A PR/MR body or comment reads in the review pane as it reads on its
  forge, by that forge's own grammar; a form one forge leaves as text
  stays text on its surface. Both: HTML wrappers around Markdown (text
  on an HTML block's own lines, up to the first blank line, is HTML, so
  Markdown syntax there is literal), `<details>` in a quote or alert,
  safe inline tags, entity references,
  images in their line at their authored size and placement, emoji
  shortcodes, `~` strikethrough, color chips, `` $`…`$ `` and `math`
  fence math, `$$…$$` as display math, CommonMark list numbering, issue, PR/MR, commit, mention
  and email references checked against the forge in one batched lookup
  per PR update, before a body mounts (a target the forge says does not
  exist is text, a found one carries its title; while the answer is out
  or could not be had the reference links by shape, so only shapes that
  cannot be prose link; a found answer is not asked for again until the
  user reloads the PR), an image that names a file of the PR's own
  repository (a relative path, or a blob or raw URL at the head branch,
  the base branch or a commit) read from the local git objects at that
  commit and boxed at its final size from the first paint (a Git LFS
  pointer shows its object when the local LFS store has it; otherwise it
  says so and links to the forge, and nothing is fetched; an SVG with
  only a ratio fills its line, as a browser lays it out), relative
  links resolved to the forge however the link is written, a numbered
  footnotes section, and heading
  anchors with `#name` jumps that stay inside the body clicked. GitHub:
  a single newline is a line break, an alert needs its marker alone on
  the first line of a top-level quote, a bare `ftp://` URL is text,
  a `<picture>` source or `#gh-*-mode-only` image follows the app's
  light or dark theme, and a bare permalink to lines of the PR's own
  repository at a full commit id shows those lines, read from the local
  git objects. GitLab: a label reference as a chip in the label's
  colors, decided from the project's label list (its first 1,000
  labels or 256 KiB of them, read once per project; past that a title is
  looked up on its own; asked again ten minutes after its answer only while a body names
  a label it lacks, which is text until then), milestone, snippet and
  epic references,
  the `{width=… height=…}` list, playable video and audio images,
  inline diff as a highlight, `>>>` quotes, front matter, `[~]` and table-cell tasks,
  description lists, JSON tables, titled alerts, `[[_TOC_]]`, and a
  bare URL that ends before an unbalanced `}` or `]`. One
  allowlist per forge decides which HTML elements and attributes
  survive, in a paragraph and in an HTML block alike: an element off it
  shows its text without the element, and scripts, styles, svg and
  iframes show nothing. Text inside an HTML block gets the same emoji,
  references, relative links and jump anchors as a paragraph. Agent
  chat's own constructs (`:term:` lists, `^sup^`, `[center]`,
  citations, MDX) are text on a forge surface. Agent chat renders no
  HTML and keeps its own grammar (typed list numbers, `~` subscript,
  italic quotes, footnote popovers). On every surface: reference-style
  links resolve across the whole message, a link inside a link leaves
  only the inner one linked, a fence's language is the first word of
  its info string, a table column takes its authored alignment, a
  block quote written left of a list item's content ends the list, an
  authored image never loads from the app's own origin, and a formula
  or diagram that cannot be drawn shows its source. Mechanism:
  `frontend/src/lib/markdown/AGENTS.md`.
- Forge reads and writes go directly over HTTPS with the token of the
  user's `gh`/`glab` login, read from the CLI at runtime and held in memory
  only: never on disk, in settings, in logs, in argv or environment, in
  diagnostics or on the wire. `gh`/`glab` stay the login, the token
  handoff and `pr create`/`mr create`. No token of our own, no stored
  token, no OAuth app. `docs/architecture/forge-transport.md`.
- Issue trackers are a scoped exception to "no stored token": the Issues
  pane uses the app's own Jira Cloud and Linear client with the user's API
  token in an owner-only key file on the owning computer, never sent over
  the app connection (rulings 2026-11-15, `docs/specs/issues.md`).

## Miscellany

- Composer shell commands (`!command`, Run on a shell code block): the app
  runs the command for every provider and always sends the output; Stop
  discards it. Codex's native shell command is not used because it never
  starts a reply. Run on a code block runs on click. Claude TUI `!` history
  is not converted. See
  [composer-shell-commands.md](specs/composer-shell-commands.md).
- Commit dialog: the changed files are listed with none selected, and a
  commit records exactly the selected files, whole. Files that appear
  while it is open arrive unselected. It stays open on what is left and
  closes after the commit that leaves nothing. Generate describes the
  selection. Neither touches what the user staged outside the selection.
  A selected file that changed after it was listed fails the commit, so
  nothing is recorded that the dialog did not show. A commit, hooks and
  signing included, gets 10 minutes, long enough for a project's checks in
  a pre-commit hook; one stopped there ends its hooks and leaves the index
  unlocked. Every other git command that runs a user's hook (push and the
  forge CLIs' create, which pushes, pull, checkout, branch creation,
  worktree add, merge) gets the same 10 minutes and the same stop. A fetch
  runs no hook and keeps the 45 second bound. During a merge,
  cherry-pick or revert a commit takes every change, so every file is
  selected and locked. Not built: hunk staging, discard, amend, push
  after commit.
- Same-pane outside-click dismissal leaving focus on body (Enter-to-send
  after a background click stops working) is accepted; type-to-focus
  covers typing.
- Keep-awake: no input-simulation tier (a GPO-lock jiggler was investigated
  and not built); persists across restarts.
- Spinner sprites: no constant animation (no GIF, no CSS animation); JS
  timer at native cadence, frame-0 freeze on reduced motion.
- Workspace links open in AO on the viewing device. Images use the
  lightbox, HTML uses the browser preview and text uses a read-only file
  view in the review pane. Preserve an open review while following links.
  Editor icons, explicit menu actions and Cmd/Ctrl-click request a desktop
  editor. Remote editing uses the viewing desktop's SSH configuration.
  Only surfaces with a workspace rewrite paths. Never pass
  `defaultOrigin` to Streamdown.
- Markdown URLs: nothing an agent shows is withheld unless following it
  would run something. Links render for every scheme except the deny-list
  in `markdown/render/elements/urlSchemes.ts` (mirrored in
  `internal/externalurl`); path-shaped image srcs load from the thread's
  machine on every surface with a workspace, including paired browsers.
  Do not reintroduce an http(s)-only allowlist.
- Images in chat (local paths and forge attachments): the timeline paints a
  derivative at the display's own density (the box width times the device
  pixel ratio, rounded up to a fixed width ladder), never upscaled, lossless
  PNG for lossless sources and JPEG only for sources that were already
  lossy, so a screenshot loses nothing visible. The `<img>` box is the
  original's pixel size whichever bytes are painted, so a resize or the
  original's arrival never moves a row. A derivative is made only when it
  is under two thirds of the original's width (closer than that it costs a
  full decode for little), except that a derivative never exceeds 16
  megapixels and an original over that is always reduced, stepping down
  the ladder as needed, because the cap bounds what a client decodes. A
  click opens the one app-level lightbox on what the timeline shows and
  loads the original behind a visible "Loading full size (N MB)" line,
  with wheel, drag, pinch, keys and a double-click between fit and 1:1;
  the same lightbox serves message attachments, which open on their
  thumbnail. On a compact layout the lightbox and Copy Image stop at the
  widest ladder tier (so a phone's webview never decodes a file past the
  cap) and the line reads "Loading sharper image"; Save always takes the
  file. A right-click (long press on compact) offers Copy Image (the
  original bytes, or that tier on compact), Copy Path and Copy Markdown
  (the text the agent wrote, written back as CommonMark that parses) and
  Save Image (the viewing desktop's Downloads folder, the Android
  document picker or a browser download).
  Bytes cross on the ticketed byte routes, never inside a WebSocket frame.
  Local derivatives are files under the data directory's `cache/images`
  (256 MiB, least recently used out), reused across restarts, so a
  screenshot is reduced once per tier, not once per pane or boot; memory
  holds a derivative only while the directory cannot take it. Deleting the
  directory, even while the app runs, is the whole cleanup.
- Voice dictation uses an outlined circle the same size as Send. It sits
  immediately left of Send on desktop and phone. It records on the device and
  transcribes on the thread's computer through its Codex sign-in with
  ChatGPT. It inserts at the caret and never sends; Escape or switching
  the pane's thread abandons a recording. Dictation is off until Settings
  > Voice turns it on for that computer, and with no dictation source on
  there is no mic. The endpoint and its 30-day retention are in
  `docs/references/voice-dictation.md`.
- Live dictation: a second source that streams the microphone to OpenAI
  with an API key while the user speaks and shows the text heard so far.
  The key lives only in an owner-only file under the config root, never in
  settings, the environment or a client. Where both sources are on, live
  wins; there is no per-device source picker. An engine that cannot
  stream uses the subscription when it is on and otherwise shows no mic.
- Read aloud: a play control beside Copy on finished replies, in Copy's
  grid, that pauses while playing and offers a restart while paused. While
  a reply is read the row adds previous section, back (10 seconds, or the
  sentence for a device voice) and next section, a rule marks the section
  being read, and a "read from here" button shows beside another section
  on hover (always on the compact layout). A reply that is not being read
  shows nothing new on hover. One reply is read at a time across the app;
  a device voice resumes at the start of its sentence, an OpenAI voice
  where it paused. Code, tables and URLs are skipped silently. It is off
  until this device turns it on in Settings > Voice, and a device with no
  voice shows no control unless the reply's computer offers OpenAI voices.
- Read aloud in OpenAI voices: a computer whose host switch is on (off by
  default) makes each section's audio with the key in its key file, one
  request per section so pace and intonation carry across its sentences,
  and the voice picker lists those voices with a preview for each. The choice
  of voice stays per device; the reply's computer makes the request, so
  the key never reaches a client. A reply from a computer that does not
  offer the saved OpenAI voice is read in the device's voice, and a device
  with no voice reads through the computer.
- Wide blocks pan inside their own box on every layout: markdown tables,
  inline diff bodies and unwrapped fenced code scroll horizontally only
  when they overflow (the `pan-x` rules in `frontend/src/app.css`), with
  an edge fade as the touch affordance. Nothing is clipped by the pane and
  nothing changes for a block that fits. Fenced code wraps by default; the
  block overlay toggles unwrap per block, recorded by content identity so
  it survives retirement and remounts.
- Markdown tables take their content width: one that fits does not stretch
  across the pane. In a cell, inline code of 32 characters or fewer stays on
  one line and longer code wraps; a table whose short code cannot fit pans.
- Chat width is a client preference stored in px at 100% Interface scale
  and rendered in rem, so the column scales with the text: Narrow 740,
  Standard 920 (default), Wide 1200, Full, or Custom 480 to 2400 (owner
  ruling 2026-12-11). Timeline rows, the cards above the composer and the
  composer share that column. Full removes the cap and keeps the message
  rail's px gutter (40px left, 32px right).
- Ctrl+wheel steps Interface scale like Ctrl+= and Ctrl+-, at most one step
  per 70ms, everywhere but the diagram viewer and image lightbox, which zoom
  their own picture. A trackpad pinch (a Ctrl wheel with no Ctrl key down)
  stays with the platform.
- Rejected from the t3-code survey, do not re-propose: hard steer, codex
  shadow homes, workspace file browser, changed-files card, global word
  wrap (per-block opt-in only), top-edge fade, favicon fetching, settled
  thread lifecycle, `iterations[-1]` context usage, prompt stash, claude.ai
  connectors, app-hosted MCP, classifier-row usage labeling, MCP toggle
  fan-out and per-thread pinning.

## Decisions still required

- Computer nicknames: retain both the Go profile nickname (`RenameBackend`)
  and the per-frontend `computer-nicknames` preference until the owner decides
  whether existing profile names must remain visible to connected windows
  after an upgrade. The spec requires both frontend-local names and readable
  legacy desktop names. Removing one system, showing Device name only during
  access approval, and relabeling each row's local nickname to Rename depend
  on resolving that compatibility requirement.
