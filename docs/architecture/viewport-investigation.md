# Viewport investigation and evidence

See the [design and migration plan](viewport-plan.md) for the proposed changes.
Production behavior remains governed by
[product decisions](../decisions.md), [scroll contracts](scroll-contracts.md)
and [current scroll architecture](frontend-scroll.md). Frontend paths start in `frontend/src/lib`.
Bare file names refer to the surrounding module or the named consumer. The baseline
is revision `b6c294af3` of this repository.

## The observable contract

Track a visible line, the user's destination, and the work required to keep
both correct. When a reader travels up 20 px and a page adds 300 px above,
the line moves down 20 px. The browser offset can increase by 280 px, or
first fall 20 px with the extra space held in layout. Both are correct.
A raw offset, a requested wheel distance and an attributed gesture each
answer a different question. A command can be superseded, refused or clamped.
Distinguish reaching the real start from running out
of scrollable space while older material is already available.

| Behavior | Keep | Question to resolve at the owning boundary |
|---|---|---|
| C1–C8, intent and travel | Synchronous escape, explicit return or an input-backed landing, momentum, nested consumption and selection | What observations are sufficient to distinguish motion from correction? C7's inert scroll end applies to intent. It can release layout space. |
| C9–C15, arbitration and opening | One landing owner, no stale overwrite, restore by identity, first paint with the right window | Which authority survives replacement, and what evidence ends a restore? |
| C16–C22, motion and geometry | Continuous following, stable reading, bounded corrections, exact row boundaries, visibility of the newest glyph | Which data comes from the platform, which is computed, and when is a measurement usable? |
| C23–C27, composition and history | Composer clearance, separate jump affordance, stable width, bidirectional paging and ordered items | Which component owns the decision to load or retain more, independently of DOM mount limits? |

Preserve the documented timing and tolerance policies during structural
changes. Test any proposed behavioral change separately. In particular,
a pause can inhibit following without transferring ownership. A stationary
tap can prepare a reading reference without detaching the reader.

## Where complexity originates

### Travel during a mutation

1. `utils/scroll/intent.ts` attributes input, including nested gestures.
   Its capture listener takes an event-time reading. `ledger.ts` classifies
   authored writes, elastic motion, shrink clamps and possible travel against
   ordered outstanding shifts. A known position alone cannot distinguish
   partially applied or opposite shifts. `chokepoint.ts` rejects unsafe follow
   writes and publishes actual readback. `grid.ts` applies platform writes.
2. `components/virtual/TimelineVirtualizer.svelte` observes the result
   during bubbling. Before a mutation, `utils/virtual/listPosition.ts`
   can already see a new offset. It retains the previous ledger value in
   `staleTop`, updates the engine and reports the difference to
   `utils/scroll/layout.ts`. The later event must count that travel zero
   additional times for layout, even if intent has yet to see it.
3. `utils/virtual/engine.ts` classifies a batch against old row geometry,
   then applies sizes. It previews the next window at the predicted target
   to avoid unmounting survivors. The adapter writes the spacer before
   committing the queued shift. The host needs a fresh target in scroller
   coordinates. A header, an existing margin, a browser clamp or new input
   can make that target differ from the engine preview.
4. `layout.ts` can keep the displacement as a margin during a native
   animation. Returning the range and writing the corresponding shift must
   be synchronous. Explicit placement restores the range before measuring
   its destination. A spring step preserves pending corrections. An explicit
   placement invalidates the old reading point and pending correction.
   Home abandons the old reading line. No inactivity timeout proves that
   native motion has ended.
5. `components/chat/ActivityRun.svelte` and
   `components/review/ReviewConversation.svelte` also supply increments
   to layout. A clip needs both the most recent observation and the last
   position credited to the reader. A scroll before paging is armed updates
   only the former. A conversation can observe movement while preserving
   a card in a resize callback. Sharing a single absolute position across
   these policies would lose information.

### Append and reflow

`stores/threadPaneScroll.svelte.ts` arms a structural change synchronously
before rendering. It also races a frame after a flush against a 32 ms timer
to ask for another observation. The first action expresses that the change
is eligible to animate. The second probes for geometry. A clipped inner
body can change without outer growth. A later Markdown measurement can
produce growth after both probes.

`utils/scroll/observers.ts` handles geometry, warm-up and reflow periods.
`resolver.ts` chooses a pin or chase and can redirect above-row shifts.
`spring.ts` owns motion and watches for growth at rest while live. It also
holds a timed structural hint. A shrink and regrowth to the previous size
can look like an authored shift. The distinction needs clamp evidence.
An idle housekeeping deadline, animation integration, intent freshness
and proof of layout completion are four different uses of time.

### Replacement and cleanup

`components/chat/MessageTimeline.svelte` can outlive its keyed list.
`timelineRestore.svelte.ts` distinguishes a thread key and switch
generation, claims navigation after asynchronous loads and saves bottom
or a semantic row anchor. `timelineJump.svelte.ts` owns visual feedback.
`utils/virtual/indexScrollConvergence.ts` follows a key through later
measurements. Withdrawing an older find must leave the newer jump intact.
A controller can outlive the list it was attached to. The keyed replacement
connects after commit and must never receive its predecessor's readback.

`timelineQuietWork.ts` gives one geometry mutation a chance to settle before
other quiet work. Its rechecks bound scheduling frequency. An idle callback
is neither a placement authority nor a guarantee that rows have measured.
`utils/virtual/measurementBarrier.ts` resolves on cancellation as well as
commit. A resolved promise alone does not certify that a new list is ready.

## Boundaries across the pipeline

### What a row means

| Fact | Current source | Constraint on any redesign |
|---|---|---|
| History position | `internal/store/paging.go`, `page_compose.go`, `history_sync.go` | Order uses turn and item coordinates. A cursor may name an unshipped member of a run. Never derive page coverage from mounted rows or the shipped endpoints. |
| Live text | `internal/triage/stream_items.go`, `stream_buffers.go`, `stores/eventsItemStream.ts` | A blank upsert can precede positioned text. Offsets are bytes. Persistence, receipt and display have different progress. Preserve creation ordering, cut fences and bounded batching. |
| Accepted history | `stores/threadSwitchLoad.svelte.ts`, `scopedTimeline.svelte.ts`, `threadTimelineWindow.svelte.ts` | Verify scope, lineage and the covered snapshot. Preserve live writes during reads, explicit loads during recovery and independent older/newer requests when their own edges remain valid. |
| Loaded content | `stores/threadItemWindow.svelte.ts`, `threadActivityRuns.svelte.ts` | Keep item identity when content changes. A run represents a range and can shed members. A viewport cut must keep visible items. |
| Presented sequence | `components/chat/timelineRowProjection.svelte.ts`, `stores/threadRevealGate.svelte.ts` | A received row can be withheld. Grouping, run collapse or promotion can change its visual owner. Find and restore resolve an ID against the current projection. |
| Addressable rows | `components/virtual/LongListVirtualizer.svelte`, `utils/virtual/heldRows.ts` | A long list holds a contiguous range within a pixel budget. An off-range key can be a destination even when it has no usable local offset. |
| Mounted and measured rows | `TimelineVirtualizer.svelte`, `utils/virtual/sizes.ts`, `plane.ts` | Mount only the window plus overscan. Preserve key identity and local plane coordinates. Exact rows skip observation. An estimate of zero is distinct from missing measurement. |
| Visible content inside a row | `utils/virtual/readingAnchor.ts`, `components/chat/ChatMarkdown.svelte` | A stable block can move within a retained row. A gap can hit a stationary ancestor. Keep platform hit testing local. A node reused for other content cannot serve as evidence. |

The history window, the browser's representable range and mounted rows
solve different problems. A single generic window would conflate data
availability, scroll extent and rendering cost. See
[timeline pages](timeline-window-pages.md), [replica sync](thread-replica-sync.md)
and [activity runs](activity-runs.md). Changes here do not grant permission
to discard loaded history or alter the wire protocol.

### One assistant suffix through cleanup

1. `internal/triage/stream_items.go#handleTextDelta` creates a block or
   advances an existing one. It can emit the delta before flushing the
   persistence buffer in `stream_buffers.go`. A durable cursor and a
   received byte offset need independent evidence.
2. `stores/eventsItemStream.ts#flushItemEventQueue` drains up to 500
   events per batch with a 262,144 character budget. An oversized first
   event still advances. The queue clears consumed references before
   releasing its backing array. Keep revert fences and upsert ordering
   when coalescing deltas. The 50 ms scheduled flush also gives hidden
   pages a path when frame callbacks stop. It cannot guarantee a latency
   bound on a blocked thread.
3. The pane can pace release. `stores/threadAssistantReveal.svelte.ts`
   keeps the canonical string, a parser checkpoint and pending suffixes.
   `stores/streamingAssistantReveal.ts` checks all mounted sinks before
   a direct append. A second representation can require authoritative
   rendering. The earlier parser checkpoint can remain valid while
   literal text already appears on screen.
4. `components/chat/markdown/streamingAssistantLiteralOwner.ts` segments
   text runs and hands them back to the renderer. Preserve grapheme
   boundaries, whitespace, links and selection. A node length target
   limits append work on one node. It does not bound a whole message.
   Keep the canonical string away from operations that flatten a long
   prefix during every tick.
5. The outer list needs a new measurement only if the box changes or a
   consumer explicitly asks for one. An append inside a capped clip can
   change its own bottom without changing the parent. The list projection
   in `TimelineVirtualizer` reuses unchanged row descriptors but still
   constructs arrays and maps when it runs. Distinguish projecting the
   list from updating just the active leaf before optimizing either.
6. At completion or replacement, retire the direct run once the matching
   representation takes over. Check `reconcileItemWrite`, `discardItem`,
   `clearPresentation`, `pruneRecords` and `disposeAll` separately. A
   canonical replacement, an offscreen leaf, a pruned item and a disposed
   pane have different remaining consumers.

Use the same distinction when sampling memory. A parser checkpoint may
own an earlier prefix for an active sink. An entity entry may retain a
completed page after its consumer copied the needed fields. Determine
what would break if the last reference disappeared in each case.

### Measurements and visible continuity

- `reconciledData` updates the engine before rendering or answering
  current-index queries. Replacing this with a later effect can pair new
  rows with an old range for one flush. Previous keyed measurements are
  intentionally available without starting reconciliation. The held-range
  planner uses them while producing the next data.
- In a resize batch, fully preceding rows count once, even when several
  rules apply. The prepend boundary includes unmeasured arrivals. The
  reading reference includes previously measured rows crossed before
  resize delivery. They have different lifetimes. Inside the reading row,
  use change in depth within the row to account for travel. Raw scroll
  distance includes corrections. A retained reference can follow a
  paragraph, a gap or a replacing diagram host. Pending height changes
  defer a fresh sample. Nested scroll can invalidate the observed block.
- `boundStraddleShift` limits movement by the net change of the row.
  This is a defensive bound with a real cost. Growth above a line and an
  equal shrink below can move the line without changing the row's height.
  A size observer alone cannot detect that case. Test a real renderer
  transition before introducing any finer observation. Also check a
  viewport exactly at the row edge followed by two rapid changes.
- Width, composer clearance, the keyboard, header, footer and inner content
  affect different geometry. An intrinsic viewport uses the full box.
  The scroll range includes the held margin. The local row plane has its
  own origin for stable rendering. Do not fold these origins together.
- A warm pane, a measured window, a Markdown completion, an empty reveal
  queue and a frame seen on screen are different outcomes. Late resources
  can still reflow after display is allowed. Preserve selection, focus,
  backward ranges, draft and row identity through live-to-settled handoff.

### Surface inventory

| Consumer | What it needs | Places to simplify or test |
|---|---|---|
| `MessageTimeline` | Continuous follow, keyed restore, paging, find, nav rail, edit/resend, selection, reconnect and composer clearance | Keep semantic item resolution here. Move browser timing out of data stores. Verify an unmounted pane cannot retain its former controller. |
| `SubagentBodyClip`, `ReviewCILogView` | A following virtual list, with a long range for logs | Preserve bounded clip sizing, log replacement, paging, find and keyboard behavior. Do not require chat item identity. |
| `ActivityRun`, `BackgroundTaskLiveTail` | Nested scrolling and live following without the outer virtual list | Check live to settled takeover, a gesture before activation, inner prepend, no-movement input at bottom and transfer to the outer reader. |
| `ReviewConversation` | Measured card changes, stable comment identity, explicit navigation | Remember visible cards and their order. Prefer a surviving visible start on reopen after fold reset. Keep live holding and reopen distinct. |
| `ReviewDiffBody` | Top start, sticky headings, file and line identity, editor and caret retention | `restoreAnchor` and `restoreFocusedEditor` call `shiftWithContent` directly. Probe concurrent measurement and native input before unifying these writes. |
| `CommitFileList`, `PatchLines`, `PullsListBody` | Start at top, preserve a row or preserve start while there | Separate initial seed from revalidation after becoming visible. Pulls waits up to four frames for focus. Test a delayed mount and focus transfer. |
| `BoardColumn`, `BacklogScreen` | Fixed offset, unread placeholders, drag edge scrolling, paging | Preserve drag and slot coordinates. Audit direct drag writes. Section paging currently searches the item array per eligible section. |
| `ReviewFileTree`, `SessionImportList` | `components/shared/VirtualList.svelte` computes a fixed-height window and keeps focus neighbors or an active descendant mounted | Keep this arithmetic path. A variable-height binding would add work and could lose tab order. Revisit only if a real list exceeds the representable height or gains variable rows. |
| Workflow run map, terminal, plain text, forms and menus | Independent navigation or toolkit ownership | Keep [run-map motion](workflow-run-map.md), terminal scrollback and simple local reveals separate. Check any call that can move an ancestor, especially focus and fragment links. |

This is an inventory of behavior families. Trace which element can move
before applying a shared rule. A write in a separate container can be independent.

### Writers outside the virtualizer

| Operation | Current path | Boundary to preserve |
|---|---|---|
| Overlay track and thumb | `components/shared/OverlayScrollbar.svelte` takes a control and invokes its writer | Settle before computing a fraction or drag origin. A drag is authored and can supersede a reveal. |
| Edge drag | `components/issues/listCarry.ts` calls the column's `scrollBy`. Board and backlog update the element directly. | Preserve after-last insertion, midpoint choice and unread placeholders. Only the attachment should update movement bookkeeping. |
| Inner review section | `ReviewOverview` uses `ReviewResizableBody` with an initial offset for Description. `ReviewMergeSection` also supplies one. Conversation omits it and restores by card. | Keep a single restoration policy per section. A staged thread jump in `ReviewConversation` uses `scrollIntoView`, which can also move ancestors. Check both the feed and the enclosing diff. |
| Same-document link | `components/chat/markdown/fragmentLinks.ts` opens disclosures and finds the nearest overflow container for a forge body. Chat transcript references are plain. | Route a jump inside a managed body through its own navigation. Prevent the outer timeline from moving. |
| Focus and text search | Pulls focuses with `preventScroll` after placement. `PlanSidebar` uses `scrollTextFind.svelte.ts` on a separate text root. | Keep focus and placement under one request in a list. The sidebar's own movement does not need a virtualizer. |
| Small local controls | Composer input follows its caret, the activity rail reveals a section, tickets and settings reveal their own content. | First identify the actual target and ancestors. Do not give simple controls a history or follow policy. |

## Concrete opportunities and limits of the evidence

These are source findings. Latency and retained bytes need measurement. Distinguish a
missing guarantee in an interface from a demonstrated user-visible failure.

### A tail default shared by six start-oriented lists

`engine.ts#currentWindow` seeds the tail until the first applied scroll.
All six standalone consumers call revalidation on mount, visibility or
restore. A long diff opening at
zero can have no scroll event to correct the initial range. The long-list
browser harness also revalidates in setup. A start-oriented list should
construct a start-oriented window. Selecting the correct initial range
matters even above the browser height cap. Initial placement cannot replace
later remeasurement after layout changes or becoming visible.

`LongListVirtualizer` checks an optional `readerInputRevision` before
moving its range and again after a tick. The controlled host supplies it.
The six standalone callers do not. The cancellation test injects one.
A movement check cannot detect a wheel or key consumed before the offset
changes. Investigate with actual input between request and reconciliation.
Also verify whether withdrawing a review find cancels the already issued
list navigation. Today's outer find listener and inner convergence have
different lifetimes.

### Identity and resource ownership

- `components/chat/useLeasedPayloadExpansion.svelte.ts` checks whether two
  required methods exist, then can bypass the lease if either is absent.
  `stores/threadPaneRoles.ts` requires them. `thread.svelte.ts` and
  `agentScopeView.svelte.ts` supply them. The hook and
  `threadRowUiState.svelte.ts` both interpret option shapes and compute
  keys. A union containing `unknown` gives callers no help. A payload
  version can change without changing which body the reader expanded.
  Removing the pane-less path would break a different use case.
- `timelineWindowResource.svelte.ts` installs a full scoped observation in
  `entityStore.svelte.ts`. Live events use `keepValue`. The entry can hold
  the former page and its touched and unheld collections beyond
  `scopedTimeline.svelte.ts#endRead`. This is a reference path to examine
  after page replacement and release. The amount of unique retained data
  depends on sharing. Preserve resource generation, read failure state,
  backend recovery and concurrent live updates if delivery can be transient.
- A structural node may carry an earlier item object while a mounted leaf
  reads the current item by ID. Project immutable grouping facts separately
  from current content. First prove which fields affect order, keys, run
  membership, decorations and completion. Preserve intentional retained
  content where no live row remains. Never use the virtual index as an ID.

### What time actually tells us

| Current mechanism | What to preserve | Removal experiment |
|---|---|---|
| Item queue drain in `eventsItemStream.ts` | Bounded ingest latency when frames stop, ordering around upserts and cuts | Keep a liveness mechanism while suspended frames are possible. It has no authority over display completion. |
| Gesture correlation, recent down and reader idle in `readerInput.ts` and `intent.ts` | Distinguish intent from movement. Reader idle also retires pending write bookkeeping through `ledger.retireUnacked`. | Exercise delayed and absent echoes, pending opposite shifts and late genuine input. Expiry must never synthesize a completed wheel. |
| Warm-up quiet period and deadline in `observers.ts` | Avoid exposing a cold estimate cascade while bounding an unusable hidden view | Check how the first usable window is evidenced when no Markdown mounts, an island fails, or a hidden list is replaced. Never treat abandonment as measurement. |
| Structural hint, follow-up nudge, width and pinned-remeasure periods | Admit a live append before its first geometry while corrections stay immediate | Compare actual commits to probes, including equal totals, late growth, edit replacement and a history install in the same flush. Remove one redundant trigger at a time. |
| Navigation convergence, landing flash, delayed focus | A later measurement may refine a destination until the reader takes over. Decoration can simply expire. | Signal readiness from the destination row. Separate visual lifetime from permission to move. Keep a finite stop for nonconvergence with an explicit outcome. |
| Two queued microtasks in reveal, literal retirement and interaction preservation | Do not retire the current text or lose focus before its successor exists | Observe renderer adoption for the current representation. Check multiple sinks and a superseded render. Do not wait for every asynchronous resource. |
| `islandSettled.ts` selector watch and `renderedHeightMeasurement.ts` frame retries | Detect a drawn or rejected island and the first usable box | Have the rendering owner publish its actual element or source error. Measure on attachment and positive resize. Verify replacement, zero width and split resize before dropping probes. |

### Where work scales

| Trigger | Present cost or retention | First comparison |
|---|---|---|
| One visible text suffix | Direct publication can reuse text nodes. Structural grouping is deliberately untracked on ordinary ticks. | Count invalidated leaves, bytes flattened, block reparses and retained nodes at fixed visible size with longer history. Include a newline-free body. |
| Data identity or held range change | `LongListVirtualizer` maps all keys and scans sizes up to its limit, sometimes builds a full index. Inner reconciliation checks the common prefix. A size change invalidates later offsets in `sizes.ts`. | Compare a text-only tick, a tail append, a middle reorder and a held-range crossing. Distinguish the first offset query after invalidation from a warm query. |
| Scroll and drag | `BacklogScreen.check` searches from the start for each eligible section. Unread slots also have model objects. | Derive section boundaries in `trackerBacklogModel.ts` as rows are built. Measure sparse lists before considering a different representation. |
| Capture or switch | `timelineSizePriors.svelte.ts` walks revealed nodes, builds signatures and merges measured and reusable heights. `priors.ts` keeps 12 thread entries with up to three geometry buckets each. `priorsStorage.ts` caps serialized rows per bucket and the index at 50 threads. | Count scans, transient arrays, serialization and cache misses for repeated switches and changes of width, expansion and typography. Serialization limits do not bound all live objects. |
| Page, prune or reconnect | Thread retention targets 800 top-level items, triggers above 1,200 and attempts a cut even during a turn above 2,400. Visible items can still prevent a cut. | Count logical members, scanned rows, shipped bytes, held and mounted rows, pruned state and remaining leases separately. Preserve history explicitly loaded. |
| Long-lived pane | Row UI, payload and highlight caches, decoded images, renderer roots, log block leases, scoped observations and native tiles have distinct release points. | Compare active, idle, closed and reopened views. Attribute live references before changing any budget. A cache limit cannot establish a whole-app bound. |
