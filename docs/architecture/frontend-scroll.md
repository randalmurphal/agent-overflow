# Frontend Scroll Architecture

Use this guide when changing chat scrolling, the virtualizer or a shared
scroll controller. For a new list, start with the
[virtual component guide](../../frontend/src/lib/components/virtual/AGENTS.md).
For the visible behavior each change must preserve, see
[scroll contracts](scroll-contracts.md).

## Owners

Keep row geometry, motion, position arithmetic and follow decisions
independent of the browser. `pnpm run check` compiles the roots in
[`tsconfig.viewport.json`](../../frontend/tsconfig.viewport.json) and their
dependencies with the ES2022 library alone. Supply measurements and write
results at the boundary. For example, `position.ts` encodes displacement on
the measured grid. Only `grid.ts` applies it to the element.

- `MessageTimeline.svelte` owns the outer chat scroll container.
- `components/virtual/` and `utils/virtual/` own virtual row geometry.
  - The DOM-free engine (`engine.ts`) turns measurements, viewport changes
    and data updates into a row window, a total size and at most one
    correction per update. `window.ts` selects rows. `sizes.ts` stores
    measurements, estimates and offsets. `priors.ts` resolves row estimates
    and `priorsStorage.ts` persists them across app restarts.
  - `listPosition.ts` converts between engine offsets and scroller offsets,
    captures the pre-layout position and delivers corrections. It
    delegates multi-pass navigation to
    `indexScrollConvergence.ts`. See the
    [virtualizer design](virtualizer-replacement-plan.md).
  - `TimelineVirtualizer.svelte` is the adapter binding the engine to the
    DOM: one lazy ResizeObserver for the scroller and every mounted row,
    scroll-event feed, spacer + absolute row positioning (`VirtualRow`),
    and the imperative handle (`TimelineVirtualizerHandle` in
    `utils/virtual/types.ts`). For chat, subagent clips and CI logs the
    controller attaches to the scroller with `'virtualizer'` as its content.
    The scroller and keyed list can mount in either order.
    `createListBinding` connects a single geometry recipient while both are
    present. The list receives write receipts before the first sample can
    place it. Replacement returns held space through the old writer, removes
    the old subscription and replays the new list's geometry. The controller
    keeps its input listeners. No extra ResizeObserver reads the row plane.
    Each sample includes full spacer height, width and the viewport's
    content-box height. The list waits for the viewport measurement before
    publishing. With stable width and viewport, growth uses
    `round(height) - round(viewportHeight)`, matching the separate CSSOM
    rounding of `scrollHeight` and `clientHeight`. Composer padding occurs
    on both sides of the subtraction. The ledger holds that range and the
    observed client height for both follow and scrollbar geometry.
    Initial measurement, shrink, reflow, viewport changes and a transition
    out of a zero range read the live range. Ordinary spring frames use the
    accepted target. Arrival and write refusal verify it against the DOM.
    Row ResizeObserver deliveries use their supplied `contentRect` directly.
    A 0×0 box is the hidden-`display:none` signal and is ignored. Do not add a
    synchronous visibility query such as `offsetParent`: it forces layout for
    every visible row while providing no information the delivery lacks.
  - Both virtualizers connect to one `VirtualizerScrollHost` for the
    lifetime of each list. Controller-backed surfaces receive the ledger's
    write notifications. Standalone lists use `standaloneScrollHost`
    (`utils/scroll/list.ts`) and read the landing from the DOM. Both
    report placements synchronously so the next scroll event can distinguish
    app writes from native travel. The board and backlog keep the offset on data
    changes. The pull request list holds the first position at the top
    and the reading row elsewhere. Other static lists hold the reading row.
    After a diff reload, pass any remaining displacement of the editor or
    line to the row host's `preserveScrollAnchor`. The list accounts for
    pending travel and keeps the right rows mounted through the gesture.
- `utils/scroll/` owns intent and programmatic writes for each controlled
  scroller.
  - `index.svelte.ts` connects the controller, observer, spring and ledger.
    `types.ts` defines the public operations. `reconnect.ts` owns recovery
    after a disconnect and `devHook.ts` exposes `window.__stickState`.
  - `resolver.ts` chooses a pin, a spring action or no change for a content
    observation. For a virtualizer correction it chooses between shifting
    the reading position and redirecting to the end.
  - `chokepoint.ts` authorizes and reports writes. A spring frame carries
    a sampled position, its target and the grid that produced it. A bottom
    pin takes only a target. Both yield to reader escape and to upward
    travel already visible on the main thread. A virtualizer target, an
    explicit takeover and a content shift each have their own operation.
    Trace labels identify the caller.
  - `ledger.ts` owns the position and shift accounting described below.
    `position.ts` samples the trajectory on the measured grid. `grid.ts`
    owns calibration and DOM writes. Live follow, layout corrections and
    index navigation use instant relative writes at every scale so they
    preserve native travel still in flight. Jump to latest and scrollbar
    grabs explicitly take over with an instant absolute write. At the end
    of the range the browser clamps the request, since `scrollHeight` and
    `clientHeight` can round separately.

    Controller content must
    not carry authored `will-change`, `translate`, or `rotate` state.
    A permanent content layer caused stale WebView2 pixels while state,
    DOM, and input remained live (bug-report-20260823T224631Z). Earlier
    promote/demote leases also caused three raster-transition flickers.
    The spring samples its continuous motion onto accepted grid positions
    (below). Real-Chromium coverage pins CSS-pixel quantization at DPR
    1, 1.25, 1.5, and 2 at default browser zoom. `grid.ts` measures the
    actual scroll lattice when scale changes; DPR alone is insufficient. It
    also pins constant hairline raster energy while fractional DPR
    turns equal CSS-space steps into alternating device-pixel displacement.
    The soak rig's `make soak-contract` check verifies quantization and
    compositor ownership in WebView2.
  - `intent.ts` is the synchronous event-sourced intent machine: wheel/scroll/
    pointer/key/touch listeners, nested-scroller gesture sessions, escape and
    re-stick, restore ownership, `OverlayScrollbar` drag integration, and
    `readerScrollActive` quiet-work gating. Intent is never geometry-inferred.
    Its target listener reads `scrollTop` once. After classification the
    controller delivers the raw position to the thumb and element content,
    and the ledger's accepted position to the connected list. Delivery
    includes clamps, elastic events and echoes of writes. Standalone lists
    and settled clips take the reading themselves.
  - `spring.ts` owns chase lifecycle. `motion.ts` owns continuous position,
    velocity, and acceleration; `position.ts` samples that trajectory onto the
    accepted scroll grid. All motion uses CSS pixels and elapsed
    60Hz-equivalent time, independently of display cadence. Each tick's
    elapsed time is the animation-frame timestamp delta, which is
    vsync-aligned; callback time jitters with main-thread scheduling and
    would turn even motion into uneven pixel steps. `cadence.ts`
    (`createFrameStep`) falls back to whole delivered frames of callback
    time only while the timestamp clock demonstrably follows another
    display (repeated timestamps, or frame counts that disagree with
    callback time).

    A damped distance/velocity response anticipates braking, and a symmetric
    jerk bound rounds acceleration changes throughout the glide, including
    streamed target extensions. The onset retains a geometric acceleration
    ramp. Large glides scale the jerk allowance with speed and reserve room
    to ease acceleration back to zero at the velocity cap. A small terminal
    distance allowance keeps landing finite without switching to a speed
    floor; position sampling still clamps writes at the actual target.

    Browser quantization never selects a speed. Interior writes retain modeled
    minus accepted position, bounding spatial error to half a grid quantum
    plus readback precision. Exact endpoint requests are selected by modeled
    proximity or crossing, not rounded readback proximity. They are not
    suppressed as redundant interior writes. A fractional endpoint can add
    one grid quantum of terminal error because the engine chooses its
    accepted endpoint. There is no displacement ladder, cadence-dependent
    floor, or frame-count landing delay.

    `grid.ts` measures the accepted increment and interior write offset on a
    private scroller, cached per document and invalidated by resize or DPR
    change. The reader's scroller never moves for calibration. DPR alone is
    not a scroll grid: a 2x display at 125% browser zoom can accept 0.8 CSS px
    increments. The grid encodes requests for the measured acceptance
    interval. Unexpected readbacks,
    clamping, and scale changes discard incompatible position residual.
    Retargeting preserves compatible residual and acceleration.

    A relative write has two rounding steps on macOS WKWebView. At the
    shell's default page scale, the DOM floors the position but the native
    scrolling tree rounds the requested delta independently. A request of
    101.5 from 100 reads back 101 while the layer moves to 102. Repeating
    that extra pixel changes the displayed velocity without changing the
    spring trace. When calibration confirms whole CSS pixel flooring in
    both directions, the grid sends the accepted integer delta for
    follow, virtualizer placement and compensation. Shifts retain the
    unsent fraction. Other grids keep their measured precision.

    At browser page zoom other than 100%, Safari can apply the unscaled
    `scrollBy` delta to its native layer. The displayed position can drift
    from the DOM even when the sampled steps are correct. Live writes
    stay relative to preserve concurrent input. Jump to latest or grab
    the scrollbar to realign the display. The desktop webview stays at
    100% page zoom when Interface Scale changes the root font size.

    The motion step allocates nothing and adds no DOM measurements. Cadence
    estimation remains diagnostic only. At 60 CSS px/s on a one-CSS-pixel
    grid, a 240Hz panel repeats native scroll positions; the controller must
    not add velocity plateaus or scheduled pauses to that constraint. This is
    a limit of the native scroll path, not of all rendering: fractional
    composited transforms can blend intermediate positions. They are not a
    drop-in replacement for scrolling; the content-layer failures described
    above must be resolved before adopting that rendering path. A readback
    measurement alone does not prove rendered precision: compare content
    geometry and rendered pixels as well.
    Regression tests compare the quantized and continuous paths at 30–480Hz,
    including 144, 165, and 240Hz, fractional grids, flooring, precision loss,
    retargets, reversals, and rate/scale transitions. Real Chromium tests
    exercise browser zoom and accepted readbacks. Native macOS, Android,
    and physical high-refresh visual acceptance remain separate test tiers.
    Carried momentum decays by the slew factor per real elapsed frame while
    parked, so a brief inter-quantum catch-up resumes at speed while a
    longer pause re-enters at the base ramp. Also owns the
    resume snap: after an observed rAF discontinuity (tick gap
    ≥1s, or document visibility resumed ≤2s ago) a chase more than one
    viewport behind snaps fully to the target (`spring.catchupSnap`
    write). The backlog accrued while frames weren't painting was
    never going to be watched, and the residual one-viewport glide the
    old clamp left is exactly the workspace-return animation the user
    ruled out (2026-08-22). Distance alone never snaps; growth arriving
    after the snap ramps up as a cold onset.
    Network catch-up has a separate, explicit boundary: the transport's
    replay completion plus any gap-triggered snapshot reads. The mounted
    timeline's `timelineReconnect.ts` holds existing bottom-follow through
    recovery, snaps received text out of the reveal queue, then releases
    after the layout flush. `beginReconnectRecovery` (`reconnect.ts`)
    compares accumulated content growth with the content-box viewport:
    more than one viewport places the bottom (`reconnect.catchup`),
    smaller growth starts a glide.
    Keyboard height changes are not content growth. Existing reader escape,
    any new outer-scroll input, width reflow, or a cancelled recovery prevents
    that placement.
    Every pane spring schedules through `utils/animationFrameBatcher.ts`, the
    app-wide native-rAF coordinator also used by streaming reveal and nav-rail
    sync. Spring callbacks use `before-dom-update`; reveal and rail callbacks
    use `dom-update`. This order lets the spring write against the
    virtualizer's previous clean geometry sample, then lands DOM work before
    paint. A callback requested while a phase is dispatching belongs to the
    next frame, and cancellation remains per callback. Do not replace this
    with one native rAF loop per pane or reorder the phases without a traced
    active multi-pane A/B and the Chromium phase-order test.
  - `observers.ts` owns content measurement and the warm-up gate. For an
    ordinary element, one ResizeObserver watches content and viewport
    together. A joint resize samples the range once and makes one follow
    decision. List samples use the same resolver and write path.
- The MessageTimeline scroll-session modules (extracted siblings in
  `components/chat/`; MessageTimeline keeps the thin `$effect` bodies
  that call into them):
  - `timelineRestore.svelte.ts` owns thread-switch restore sessions:
    switch-edge bookkeeping, scroll-snapshot save/restore, and the
    scroll-to-item flow.
  - `timelineSizePriors.svelte.ts` owns per-thread, per-row size priors,
    including the `ROW_KIND_ESTIMATE_PX` floor-biased kind estimates,
    the priors capture/persist cadence, and the lazy-once
    width/expansion validity check. Installs the localStorage
    persistence adapter (`utils/virtual/priorsStorage.ts`) at module
    scope.
  - `timelinePaging.ts` owns load-older/load-newer gates and handlers.
  - `timelineWindowAnchor.svelte.ts` protects visible rows during a cut and
    holds the lower edge across activity-run layout changes.
  - `timelineRowProjection.svelte.ts` owns the node-derivation pipeline:
    structural grouping (subagent/wait/read groups), the reveal gate
    (`revealedNodes`), rail classification, and response-pill duration.
  - `timelineDiagnostics.ts` owns render/state tracing and the dev-only
    memory-stats, pane-geometry, row-resize, margin-divergence, and
    reasoning-tail-jump checks.
  - `timelineQuietWork.ts` schedules pruning, viewport fill, activity-run
    collapse and row-size cache updates on structural changes and native
    `scrollend`. Each pass checks current state. If reader input or a
    glide blocks work, the scheduler rechecks because a glide can stay
    armed after its last scroll event. At most one pass per callback
    changes geometry.
    Its activity-run pass additionally uses
    `timelineVisibilityGeometry.ts`: a hidden document makes cached
    virtualizer geometry ineligible to prove an off-screen fold until the
    existing content-geometry subscription produces a new visible,
    post-flush sample. The barrier is pass-local so background row-UI and
    recent-window memory bounds keep their established cadence.
  - `timelineRowUiPrune.ts` bounds per-row expansion-handle retention
    to a buffer around the visible range plus the tail (a quiet-work
    pass on the 'always' rung: it mutates no visible geometry and must
    keep bounding memory mid-stream).
- `components/chat/ActivityRun.svelte` owns the one nested scroller that runs
  the same physics as the pane: a height-capped clip over a stretch of
  activity rows, with a second controller instance on the tail run only
  (the newest REVEALED run, `node.atTail`, and not `live`, which ends
  mid-stream when closing prose arrives behind the reveal gate).
  Geometry and window math live in `utils/activityRun{Clip,Window}.ts`,
  per-run state in `stores/threadActivityRuns.svelte.ts`. Full architecture:
  [`activity-runs.md`](activity-runs.md).
- `ThreadPane` owns the scroll-controller registration slot so shared
  surfaces can pause or notify scrolling without reaching into component
  internals. It is **single-occupancy and belongs to the surface that owns
  the pane's scroll container**: `MessageTimeline`. A controller *nested
  inside* it (the activity run's) never registers.

  The slot is `$state.raw`, and that is load-bearing rather than a
  micro-optimization: `detachScrollController` decides whether a teardown
  is stale by comparing the incoming controller against the registered one,
  and a plain `$state` proxies the object on assignment, so the comparison
  is false even for the same controller. It never cleared. A torn-down
  controller, and through it the detached scroll subtree, stayed reachable
  from the pane for the pane's whole life. A controller is a handle: no
  consumer reads data through it, they all re-read the slot.
- `threadScrollSnapshots.ts` owns semantic per-thread scroll snapshots:
  `{ kind: 'bottom' }` or `{ kind: 'anchor', itemId, offsetTop }`.

## Thread Switch

`pane.switchThread` is the entry point. It snapshots the outgoing pane,
installs a bounded cache snapshot when present, and verifies it with
`SyncThreadWindow`. A missing or stale snapshot gets a viewport-sized
page from that call. The timeline stays hidden until verification, so
scroll restoration uses the final window instead of the staged one.

The pipeline itself (`snapshotOutgoingPane`,
`installCacheOrFreshState`, `installReplicaWindow`, `runItemWindowSync`,
`applySyncResponse`, `runParallelLoad` and `refreshFromBackend`) lives
in `frontend/src/lib/stores/threadSwitchLoad.svelte.ts`;
`thread.svelte.ts` keeps the pane state it writes through and exposes
the two methods as one-line delegations.

The switch edge is not the only cache writer: pane close is the other
(`pane.snapshotForClose` → `snapshotPaneForClose`, called by
`destroyPane` before `clear()` empties the items, and by
`startDraftPlaceholder` when "+ New" replaces a mounted thread). Both
edges share `cacheOutgoingWindow` (size priors, write-back timer
retirement, the L1 snapshot + durable replica), so a reopened thread restores warm instead of cold-fetching
and paying the estimate→measure cascade as a visible spring
(bug-report-20260822T020840Z: every reopen in the trace was
`source: "fetch"`). The close path skips a thread the store no longer
lists, because deletion flows evict every cache tier via `removeThread`
before closing panes and the snapshot must not resurrect the window.

The switch runs `SwitchThread`, live-state hydration, recent-turn fetch,
and the initial slice under one `Promise.allSettled`.
There is no second wider-window load on switch. Older history pages in
lazily through `pane.loadOlder()` when the user scrolls near the top, with
the manual "Load older messages" button as the explicit fallback. The
bottom edge mirrors this: when the window has been cut away from the
tail (`hasMoreNewer`), scrolling near the bottom pages forward through
`pane.loadNewer()`, with the "Load newer / Jump to latest" control as the
fallback.

The controller sends native travel and overlay drags to
`timelinePaging.readerMove`. An authored placement, spring step or layout
shift updates the virtualizer, snapshot and navigation rail without
requesting history. Upward gestures also probe the older edge directly
through `readerGesture`, including at the top where scrolling is clamped.
When the prefetch zones overlap, only upward travel or an upward gesture
can load older history. The newer probe requires disjoint zones.

Both auto-load triggers share one direction-agnostic gate
(`createAutoLoadGate` in `timelineScroll.ts`). It is gesture-armed:
a completed load disarms the edge until a reader gesture or the 350ms
cooldown expires. A compensation never arms it. The gate checks the clock
when probed and belongs to the current thread. Loading either edge leaves
scroll ownership intact. Only an explicit jump can request a new landing
when its response arrives. The window owns the progress guard: each edge
has a stalled flag (`olderStalled` / `newerStalled` on
`threadTimelineWindow`). A page load at that edge (auto-load, the viewport
fill, the Load older and Load newer buttons, an agent digest's boundary)
sets it when the page lands or fails with the edge still at the cursor it
asked from; a live upsert that moved the edge while the page was out
leaves it open. The cursor writer clears it whenever that edge's
cursor changes (a later page, a cut, a reset), and a replacement (a
refresh, a jump, a thread switch) or a conversation revert clears both,
also where a cursor keeps its value. A load starting
does not clear it, so a click that fails again leaves the edge stalled.
Automatic paging skips a stalled edge: auto-load passes the flag to
`shouldLoad` as `stalled`, the viewport fill reads it, and so does an
agent digest's boundary when it comes into view. A click on a boundary or
a Load button still asks. A refused page (its edge moved while it was
out, **Load Paging** below) sets nothing and leaves the gate armed, so the
next scroll or gesture probes. The flag compares the **full** cursor
(`oldestLoadedCursor` / `newestLoadedCursor`), turnIndex **and** itemIndex.
Keying the guard on turnIndex alone latched auto-load off on long
single-turn threads, where paging advances the item floor but never the
turn floor (incident bug-report-20260616T143320Z): a 400-item turn 57
loaded once, then the guard read 57 === 57 and refused every later
auto-load until a manual click. Neither direction re-anchors after the
load: the prepend (older) and the head-prune (newer) hold the reading
position through the virtualizer's `shift` head-splice compensation (see
**Load Paging** below), so auto-load-newer never scrolls and
auto-load-older leaves the user exactly where they were reading even if
they keep scrolling as the page arrives.

`threadItemCache.ts` is a small LRU of visible-window snapshots, not a
full-history cache. It rejects oversized snapshots, evicts inactive
threads touched by persisted mutations, evicts any thread at a turn
boundary (`evictStaleWindowCaches`, the only wire signal a closed thread
still receives), and force-evicts same-thread reloads so revert/reload
flows do not paint stale rows.

`mergeMissingItemsById` is the merge contract for initial load and older
paging. Existing in-memory rows keep their references; missing rows are
added and the result is sorted. This preserves row identity (and the
engine's index-keyed measurements) while remaining correct under
persist-then-emit ordering.

Sort-position changes are the one merge outcome that is neither a tail
nor a head change: an upsert that moves a row (e.g. a queued message
repositioned to the turn tail on interrupt) re-sorts `items` at the
same length. The virtualizer compares row keys every beat
(`utils/virtual/keys.ts`); a change that isn't a pure head/tail splice
remaps measured sizes by row identity (`engine.applyKeyedReorder`)
instead of leaving them position-keyed. The remap (not an
invalidation) matters because a moved row keeps its DOM size, so no
ResizeObserver delivery follows the move; a stale position-keyed entry
would never self-correct and rows below the move point would render at
wrong offsets (overlap) until an unrelated resize. The reorder's
compensation is anchor-based: the row under the viewport top (or the
nearest surviving row after it, when a mid-list splice removed it) is
held stationary. That is exact for length-changing keyed splices such as
the review pane's collapse/expand, not just same-length reorders.

## Load Paging (keyed mutation inference)

Fetching a page leaves scroll ownership unchanged. While a request is
pending, a following timeline still tracks growth at the tail. A reader
in history keeps their anchor as rows arrive.

`loadOlder` grows the window at the head and, past
`ACTIVE_TIMELINE_WINDOW_MAX_ITEMS`, cuts the tail in the same commit
(`hasMoreNewer` offers it back). `loadNewer` mirrors this: it grows the
tail and cuts the head. Both cuts keep the page just fetched and every
visible row (**Live Window Bounds** below), and the paired mutations
commit before one final Svelte flush. Each edge has its own generation
in `threadTimelineWindow.svelte.ts`: a page is refused only when a cut
or a replacement dropped the edge it extends, so an older page and a
newer page can be in flight together and both land. A navigation and
Jump to latest replace the window and hold both edges while they load.
The virtualizer
compares the previous and next key sequences before exposing render data and
classifies the combined change as head, tail, unchanged, or a general keyed
mutation. Callers cannot label a mutation or leave a mode bit armed.

On a pure **head** change `applyLength` splices the size store at the head
(`spliceHead`) and reports a `head-splice` displacement. The engine uses
the distance to preview the next window. `listPosition` combines it with
any header change and resolves the destination at commit, including reader
travel and any browser clamp. A header-only
resize leaves a reader inside the header in place. A pure **tail** change
does not shift the reading row.

While the new rows measure, the virtualizer keeps the retained row that
spanned the viewport top in place. A `shift` preserves this anchor. Reader
travel, placement and spring frames end it. A pending shift survives a
spring frame because the layout change still needs to land. A placement
or overlay scrollbar move chooses a position in the new layout and clears
the pending shift, even if the offset stays the same. See "head-splice
hold and authored writes" and "scrollToIndex" in
`timelineVirtualizer.browser.test.ts` and the cached-thread return in
`timeline-return-pinned.spec.ts`.

A combined head-and-tail page replacement uses `applyKeyedReorder`, which
carries every surviving measurement by key and anchors the nearest surviving
visible row. Priors need no remap
step across the splice: they resolve per-row against a content
signature (`utils/virtual/priors.ts`), not a position, so there is no
index-keyed prior state left to shift. Duplicate keys fail at the virtualizer
boundary instead of corrupting the measurement map.

The paging cuts apply directly (the dropped end is always opposite the
reading viewport, so there is nothing to veto or restore). The streaming /
settle cut keeps an explicit anchor-survival guard
(`canPreserveTimelineWindow`, below) because it fires under any viewport.
The pane owns and commits the retention mutation. The viewport answers
which rows it shows and whether the visible anchor survives.
`<TimelineVirtualizer>` independently classifies
the filtered/grouped `revealedNodes`, so a Read group, notification filter,
subagent group, or reveal boundary cannot make pane-level direction metadata
corrupt the rendered size store.

## Live Window Bounds

The loaded window is a bounded range around the reader. Past
`ACTIVE_TIMELINE_WINDOW_MAX_ITEMS` top-level rows a cut keeps
`ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS`, and every path that grows the
window (streaming append, settle, `loadOlder`, `loadNewer`) cuts through
`keepWindowNearReader` in `threadTimelineWindow.svelte.ts`. Three rules
bound every cut:

- **A window holds only rows of its scope**, the frontend half of the
  backend pagers' `topLevelItemsFilter` rule: the main window holds
  top-level rows and a scoped window its root's direct children
  (`threadItemWindow` refuses anything else). Caps count the rows the
  timeline renders as entries (`isWindowedTimelineRow`).
- **Visible rows are kept whole.** The timeline reports every item the
  viewport shows (`visibleTimelineItemIds`, members of collapsed runs and
  groups included, null while holding the bottom), and the cut keeps that
  range and spends the rest of the target on buffer. The policy decides
  where the buffer goes: `oldest` (after `loadOlder`) keeps the head so
  the page just fetched survives, `newest` (after `loadNewer`, and under a
  bottom-held reader) keeps the tail, `centered` (the streaming cut under
  a reader up in history) buffers both sides and drops the live tail,
  which `hasMoreNewer` offers back through load-newer and jump-to-latest.
  A cut that would still drop the row under the reader
  (`canPreserveTimelineWindow`) is deferred at any count; nothing forces
  it.
- **A dropped edge is loadable again.** The commit sets `hasMoreHistory`
  or `hasMoreNewer` for whichever side it dropped, so the rows are one
  page away and the auto-load probes bring them back.
- **An edge never lands inside a run the registry cannot describe.**
  `snapCutEdgesOffRuns` moves a cut's edge off an activity run unless the
  run's record can count the members past it, in which case the dropped
  members are shed into the record and the run keeps its header honest
  ([timeline-window-pages](timeline-window-pages.md) §6).

Pages are sized in rows, and a window whose rows collapse into a few
activity runs can be shorter than the viewport plus both auto-load
zones, a height at which no scroll offset reaches a trigger. The quiet
scheduler's `viewport-fill` pass (`timelinePaging.ts#maybeFillViewport`)
pages one section per pass, older first, until the window is taller
than `clientHeight + 2 × AUTO_LOAD_OFFSET_PX`, there is nothing more to
page, or the window holds `ACTIVE_TIMELINE_WINDOW_TARGET_ITEMS` rows.
It waits for the content-geometry sample's `windowMeasured` so estimates
do not trigger unnecessary pages. Fetching never suspends follow. A resize
or a new stream chunk can arrive before the page.

A mounted timeline normally defers the
cut to visual quiet because reconciling hundreds of rows is still expensive
main-thread work. Correctness does not depend on that timing. The
virtualizer keeps surviving rows on one stable mounted paint plane, preserves
their local coordinates across keyed structural changes, and lets the plane
origin absorb content-space relocation. The outer spacer changes document
height without becoming the raster surface, so there is no
remove-all intermediate render.

Wire settle is not the end of the visible
stream: the reveal smoother keeps draining the tail for seconds after
the turn completes, so a settle-time cut landed its flush, the most
expensive in the app (78–186ms in the bug-report-20260801T214455Z
traces), inside the glide the reader was watching. `settleTurn`
therefore only *records* the cut as pending
(`settleRecentWindowPrune`) when a mounted timeline is behind the pane;
the quiet scheduler (`timelineQuietWork.ts`) runs
`retryDeferredRecentWindowPrune` once no glide is running or armed. A
pane with no timeline (headless) cuts at settle
directly. The streaming append path defers the same way while a turn is
active, until `ACTIVE_TIMELINE_WINDOW_HARD_CEILING_ITEMS`, past which
the cut runs mid-stream. The ceiling ends the deferral only; the
visible-row rule holds at every count.

Subagent child rows never enter the main pane. Its item stream drops a
row outside the window's scope, so the pane keeps no per-child state. A
collapsed card reads its descendant count and preview from the backend
decoration on its launch row (`decoratedSubagentAggregates`), which triage
re-pushes after the children are written (`internal/triage/wire_items.go`).
Inline cards and agent panes own independent paged scopes and receive live
children through the timeline mutation fan-out; navigation to a child opens
the agent pane.

## Run Height Changes

`ThreadActivityRuns.setCollapsed` and `releaseOpenedLive` bracket the
mutation with `withViewportBottomHeld`. The source determines the work.

- A reader toggle holds the viewport's lower edge. A following pane
  re-pins to the new end. A reader in history keeps the last visible row
  at its current distance from the bottom (`captureTimelineTailAnchor`).
  Expansion spends the scrollback above the viewport first.
- Automatic releases run during visual quiet. A following pane yields to
  an armed or active glide. While reading, ordinary relative engine
  compensation absorbs the offscreen change.
- `expandForReveal` belongs to an explicit jump. The jump sets its own
  destination and needs no hold.

`timelineWindowAnchor.svelte.ts` pauses automatic writes through the DOM
flush and fresh measurement of the affected mounted runs.
`holdForRowMeasurements` lets the caller release the hold when the rows have
reported or left and the list commits, even at unchanged heights. Aborting
the request or destroying the list also ends the wait. Resolution alone
cannot establish that a row was measured. A newer hold, reader input,
a navigation landing or a switch withdraws the old request. A hold cannot
cancel a navigation. A re-pin
can only continue existing follow and yields to visible upward travel, even
if the input event has yet to arrive.

`scrollToIndex` converges by row key. Each pass resolves the current index
and records the offset the browser accepted. A prepend can change the index
and a footer can extend the range beyond the rows. Subsequent measurements
correct the destination only while the reader, another navigation or the
spring has yet to move on. A removed key ends the request. The settle
window includes two rendered frames after 150ms so busy frames can still
deliver measurements.

Once the destination is measured, align-end convergence corrects its offset
and excludes subsequent growth of the row itself. For a target clamped to
the list end, the same rule applies to the measured tail. A new log line or
a resumed stream then belongs to the surface's follow policy.

## Warm-Up And Restore

A fresh timeline mount places unmeasured rows at estimated heights and
corrects them as the per-row ResizeObserver fires. On long threads that
correction can shift the viewport by hundreds of pixels, so chat hides
`contentEl` while `!stick.isWarm`.

The warm-up deadline (`FAILSAFE_MS`) belongs to the surface. A mounted
list owns its measurements and quiet timer. Replacing a list discards
that evidence and keeps the deadline. Before the deadline, reveal
requires a geometry sample from the current source.

MessageTimeline supplies `anyMarkdownSettledSinceArm ||
mountedMarkdownCount === 0` as `quietContextSignal`. Mounting the first
markdown row withdraws the absence signal. A false signal cancels the
quiet timer and holds reveal until the signal changes or the deadline
expires. Without a signal, measured geometry can settle on its own.

- When every mounted row has been measured and the largest first
  correction fits `WARMUP_SETTLE_EPSILON_PX`, reveal immediately. Stored
  row measurements (`utils/virtual/priorsStorage.ts`) let a revisited
  window meet this condition on its first measured pass.
- Otherwise each sample restarts `QUIET_MS`. With a settled signal, a
  small nonzero height correction earns `SETTLED_QUIET_MS`. A first sample
  or a larger correction uses the full interval. A width-only update
  keeps the interval selected by the last height change.

`beginRestore()` resets the outgoing geometry and arms warm-up before paint.
Once verification completes, `finishRestore('bottom')` places the end and
reopens measurement warm-up only if the restore still owns the viewport.
A saved anchor instead navigates to its row. Composer and viewport changes
arrive through the ordinary geometry path, including after the first frame.

An empty window can settle while `ListThreadSliceAround` is in flight.
`armInitialSliceWarmup` in `threadPaneScroll.svelte.ts` re-arms the gate
synchronously with `applyInitialSlice`, before the new rows mount.

- **Initial slice only.** Streaming appends, reveal-gate releases, and
  load-older/newer pages mount against content the reader is already
  looking at.
- **Rows only.** An empty result re-arms nothing: there is no cascade to
  hide, and holding the gate would sync-pin the first streamed tokens
  instead of gliding them and park an empty pane behind the 2.5s
  failsafe. Empty panes stay visible, as the placeholder→materialized
  path already treats them.
- **First content mount only.** With the IndexedDB replica
  (`docs/architecture/thread-replica-sync.md` §6.1), staged rows stay
  unmounted through verification. `runItemWindowSync` arms the warm gate
  immediately before releasing the final window, including a page-less
  cache validation. A retry over visible rows re-arms only for a first
  mount or a backend lineage change.

A warm sync that returns a page refreshes the retained timeline extent
before replacing visible rows. `threadRetainedTimelineRefresh` assembles
bounded pages off-screen, then refreshes explicitly loaded activity-run
members. This prevents a byte-limited first page from shrinking the
transcript below the viewport while older pages arrive. Reader windows
retain their coordinates; tail catch-up stops at the prior floor or its
retained row budget. Only freshly read rows enter the replacement.
A multi-read window is not attested by the initial sync stamp; subsequent
sync verifies its held-window digest. A `fresh` answer keeps the painted
window without additional reads.

`onWarmupArmed` clears the timeline's typesetting evidence for each
measurement cycle. A same-thread reload changes `pane.switchGeneration`
and starts a new restore even when `pane.threadId` stays the same.

The controller also exposes `warmReason` alongside `isWarm`: which of
`'quiet'` / `'failsafe'` / `'settled'` / `'skip'` last opened the gate, or
`null` before it has opened for the current cycle. It is reporting-only
(see "Cold-load trace" under Diagnostics); no consumer should branch
scroll behavior on it.

## Intent And Programmatic Writes

Keep the observations below separate even when their values usually agree.

| What the owner needs to know | When the distinction matters |
|---|---|
| Requested distance and actual travel | Two wheel notches can overlap. A placement and its scroll event can arrive between them. |
| Latest position and movement credited to a gesture | A clip can scroll before it arms paging. The next wheel starts from that position. |
| Live position, last accepted position and pre-layout mark | A resize can observe travel before the scroll listener. A shrink can then clamp the browser between planning and writing a correction. |
| Depth inside a row and physical offset | Releasing space held for a prepend changes the offset while the same line stays in place. |
| Follow ownership, permission to write and an armed animation | A selection or layout pause can inhibit writes. A live animation can be at rest with no frame scheduled. |

The 180 ms reader idle period lets quiet work resume and retires pending
shifts in the ledger. A held finger or scrollbar postpones that work.
Silence cannot finish a wheel step or release a layout margin. The
[append and correction windows](#live-content-animation) apply to layout
deliveries independently of reader activity.

Bottom geometry and user intent are separate. The viewport can be near
the bottom while the user has escaped bottom-follow. Upward wheel, key,
touch, middle-button autoscroll, or scrollbar-gutter pointer intent
escapes synchronously when it targets the timeline or a descendant. A
touch drag keeps its baseline until the finger has moved more than a pixel,
so a slow drag's travel adds up instead of being dropped step by step. A
navigation key whose target consumes it (a writable, enabled textarea or
text-type input, a select, or content whose `isContentEditable` is true)
moves a caret, not the scroller, and is neither escape nor down intent. A
readonly or disabled field, a checkbox, or a button in a non-editable
island of an editor leaves the key to the scroller. On macOS an
unmodified Home, End, PageUp or PageDown scrolls instead of moving the
caret, even in an editor: it moves the editor when the editor scrolls and
can move that way, and the scroller otherwise, so it is key intent like
any other scrolling key. A key that scrolls is attributed like a wheel
(see "Nested Scrollers And Gesture Attribution"): one a nested box or the
editor consumes is neither escape nor down intent.

After escape, downward reader input can resume follow on arrival. A
gesture longer than `AUTO_FOLLOW_BOTTOM_EPSILON_PX` can land within that
band. A shorter gesture must reach the browser clamp, so trackpad recoil
cannot undo an escape a few pixels from the end. Down input at the clamp
produces no scroll event and counts immediately once it offsets any
upward input still waiting for its first scroll.

`intent.ts` records the requested distance for that tolerance separately
from `downLanding`, the travel still expected from native scrolling.
The 250 ms recent-input window accommodates acceleration. Each additional
downward movement in that window renews it. A delayed event can still
complete a pending landing after the window closes.

- Wheel and page inputs provide a pixel distance. Each downward movement
  spends that distance. Less than one pixel left counts as spent.
- Arrow and touch inputs allow one unbounded event. The finger's drag
  distance still determines touch tolerance.
- End can span multiple events without a distance limit. A placement or
  follow write ends it. Upward motion and browser shrink clamps cancel
  pending landings.
- A native scrollbar drag can land anywhere in the full arrival band.
  A thumb release targeting the scroller can precede its last scroll.
  That movement belongs to the drag within the same session gap as touch
  and wheel. Cancellation, window blur and release elsewhere end the drag
  immediately.

Rows can grow while the gesture is in flight. The same input sample
records the end the browser showed when the reader aimed at it. A pending
landing there also counts and the controller follows the new end.
Coordinate shifts translate this target without spending travel.
A placement clears it. See [contract C5](scroll-contracts.md).

Selection pauses motion while the primary button is held and the
selection intersects the scroller. The clock continues to advance. A
scroll during selection escapes. Pointer events report the current
`buttons` mask, and native drag start and blur clear it because a drag
can consume the release outside the page. Explicitly draggable elements
own their drags. A drag on selected transcript text stays in the page.

`intent.ts` owns one synchronous `owner`.

- `following` permits automatic motion unless a pause is active. Pausing
  keeps ownership. The final release reconciles the current end.
- `reading` leaves placement to the reader. Only attributed arrival or a
  new explicit destination can resume following.
- `restoring` reserves the initial position until `finishRestore`, an
  anchor landing or cancellation. Input and explicit navigation revoke
  that reservation. The jump button stays hidden during restore.

Templates subscribe to that same value. Teardown and callbacks see a change
in the same event, including before Svelte flushes.

A native scroll can precede its wheel event. The ledger can also see
upward travel before the scroll event. Follow yields in either order.
`UnclaimedTravel` in `readerInput.ts` retains the movement for the gesture
session. A wheel attributed to the pane escapes synchronously. If the move
was unclaimed, for example from focus, a deferred follow recomputes the
current target at the end of the session. Movement alone never grants or
revokes ownership. A browser clamp is a range change.

Use the operation that owns the destination.

- `jumpToBottom` opens a surface at the end or lands an explicit request.
  `followReplacement` starts following a replacement whose tail is still
  being rendered. `readAt` takes the reader to a row or position and
  `stopFollowing` starts reading in place. Both advance the input revision
  before placing the reader, so a pending row jump loses control even when
  the offset stays the same.
- `repinBottom` preserves ownership across layout work. The virtualized
  form takes the list, its last index and the source of the layout change.
- `observe` reports geometry or content. `pauseAutoScroll` suspends ordinary
  follow during a layout transaction. `preserveScrollAnchor` holds a
  disclosure through its DOM flush.
- `listRef.scrollToIndex` uses the host's `applyScrollTarget`. The engine
  reports changes above the viewport separately through `onCompensation`.

Standalone lists write through `standaloneScrollHost` in `utils/scroll/list.ts`.
They use `shiftWithContent` and report the landing to the list. Controller
writes flow through `chokepoint.ts` into the position ledger
(`utils/scroll/ledger.ts`). The ledger owns the following state.

- `knownTop`: bounded content-coordinate position (`[0, maxScroll]`), keeping
  macOS elastic rubber-band overscroll (`< 0` or `> maxScroll`) out of content
  coordinates so bounce return never triggers a false clamp or reader move.
- Pending coordinate shifts. A shift carries the unspent fraction and
  records applied movement in a bounded FIFO until the browser acknowledges
  it. `observe()` and `liveTopForMutation()` use the same `resolvePendingEpoch`
  decoder for partial and coalesced commits. A placement establishes a fresh
  baseline and retires pending shifts. This distinction holds even though
  both operations can issue a relative step.
- Monotonic `clampSeq`, cumulative `totalClampDelta`, and `knownTopSeq`:
  `clampSeq` increments whenever the live DOM range shrinks beneath `knownTop`
  (`knownTop > maxScroll + 1` at the new `maxScroll`), so sentinel oscillation
  recovery compares the entry sequence with the current one. A
  `ScrollShiftMark` captures the pre-layout top, known position and
  clamp history together. Only clamps since that mark can reduce a
  negative shift. A displacement measured after layout has already
  absorbed any clamp. For public offset reads, `positionRevision()`
  counts both kinds of commit. A list measurement stays current until
  the controller accepts a newer position, even at the same offset.
- External targets round the content and viewport heights separately
  to match CSSOM integer geometry. The spring verifies against live
  geometry at sentinel entry and final arrival to avoid a fractional
  gap on floor-on-write engines.

Architectural guardrails:

- `scrollContracts.static.test.ts` confines DOM writes to the calibrated
  grid, with the ledger as its only production writer. It also checks
  nested scroller registration, host wiring and intent ownership.
- Architecture rules backed by owning code and behavior tests:
  - Route custom scrollbars (`OverlayScrollbar`) through
    `stick.overlayScrollbarControl` instead of writing `scrollTop` directly.
  - Never reintroduce resize-correlation budgets/windows or
    geometry-inferred reader intent (`scrollTop !== knownTop` never implies
    reader movement by itself).
  - Never call `scrollIntoView()` on a virtualized row or add smooth
    scrolling to `scrollToIndex`.
  - Never read a live estimate callback in `SizeStore` after latching an
    item's initial estimate: `offsets[]` and `getItemSize()` must agree until
    a real measurement lands.

`prefers-reduced-motion: reduce` forces sync-pin behavior regardless of
requested animation mode. The app's `lowPowerMode` setting rides the same
gate (`motionReduced()` in the controller): spring glides keep rAF,
geometry reads, scroll writes, and browser paint work active every frame,
so low power means instant placement everywhere, including landing an
in-flight chase on its next tick when the setting flips mid-glide. The
same setting also snaps the streaming reveal to per-wire-chunk mutations
(`PerItemSmoother`'s `revealImmediately` seam) and suppresses the
activity shimmer.

## Engine Compensation Routing

The engine reports how far content above the viewport moved when rows
resized (`remeasure-above`) or the list gained or lost leading rows
(`head-splice`). `listPosition.ts` combines changes in one flush using the
first pre-layout position and clamp mark. The virtualizer applies the new
spacer height after row layout, then commits the correction before paint.
This order gives the writer the new scroll range.

### Native travel during layout

An instant `scrollBy` can stop an in-flight wheel or keyboard animation
in WebKit. `utils/scroll/layout.ts` protects the gesture from the wheel
or navigation key event, even when a resize precedes the first scroll
event. A change in position outside the writer's own moves also starts
protection. The content box receives the opposite of the correction
until the gesture ends. For example, if 200 px
of history arrive above the reader, a margin of −200 px keeps the same
line in place while the browser finishes the gesture.

The engine measures from row zero. The top of a row relative to the
viewport is `header height + signed margin + row offset - scrollTop`.
The mounted plane's local origin cancels out. The scrollable extent
includes the margin, while an intrinsic viewport sizes itself from the
content box. On native `scrollend`, the layout owner removes the margin
and passes the distance to the writer in the same call. The writer
accounts for travel already visible in the DOM and any clamp caused by
the new range. If the reader scrolled up 20 px during the prepend above,
`scrollTop` finishes 180 px higher and the line moves down 20 px.

A pause in event delivery cannot release a correction. The browser may
still have travel queued. If input produces no `scrollend`, the margin
can stay in place until the next gesture ends, a range boundary,
navigation or detach. The range and scrollbar reflect that layout.

Near the start, a prepend can put rows above physical zero and a shrink
can leave space before the first row. Restore the range within one
viewport once the requested upward pixel-wheel travel has landed. Each
wheel adds to the distance still outstanding. The layout owner compares
each measurement and scroll event with its last observed position. A
resize that reaches the new end by clamping contributes no travel.
Placements update that position without paying down a wheel step. A clip
also records movement before it arms paging, so an earlier scroll never
counts toward the next wheel. Line-mode wheels and relative keys such as
Page Up restore at the edge or at native `scrollend`.

Explicit navigation restores the range before measuring a destination.
Home targets the start of the loaded list. While that key animation is
in progress, the browser owns the absolute position. A resize or prepend
changes the range without holding a margin or issuing a scroll write.
A new gesture takes over immediately.

Activity clips and review conversations use the same layout owner.
Their measured shifts already account for any clamp at measurement.
`timeline-wheel.spec.ts` checks travel of visible text against the
browser's own uninterrupted wheel and Page Up distances.

### The row that spans the viewport top

`createReadingTracker` in `utils/virtual/readingAnchor.ts` keeps the
last reading point in a measured layout. Changes above the line count
in full. Within its row the tracker measures movement relative to the
row top, so earlier rows are counted only once.
The engine bounds this correction by the row's change in height. Growth
above the line offset by equal shrinkage below it in the same row gives
no height change to correct.

When control passes to the reader, sample the center of the visible row
one pixel inside the top of the scroller. On touch, take the sample at
contact so an earlier block can resize before the first drag without
moving the text under the finger. A tap leaves follow active. Use the live
position for the initial sample because the DOM can already reflect
travel that has yet to produce a scroll event.

For short streaming timelines, `timelineTiling.svelte.ts` gives WebKit
a wider scroll box to keep the backing tiled as rows grow. The viewport
clips the extra width. Size the rows and measure wrapping against the
viewport. Apply width changes on the next frame, outside resize delivery.

Sample within the visible part. A margin between blocks hits their
parent, which can stay still while the paragraphs move. The caret at
that point identifies the adjacent blocks. Anchor the following block
in the gap and keep the preceding block's bounds for upward travel.

A scroll event can arrive after layout changed but before measurement.
Use the change in depth inside the row to locate the reader in the old
layout. A correction for earlier rows or a released margin can change
`scrollTop` without moving the reader inside the message.

An upward step can enter or cross a whole resizing row. While the old
line remains in view, check the height of the new row and any measured
rows crossed on the way. If a height disagrees with the engine, keep
the old point until measurement. Resolve the sampled row's index again
after any prepend. A row above that line counts in full even if the
viewport now starts inside or above it. Hidden rows waiting for a first
measurement still use the viewport and prepend rules. A reflow before
the first sample has no earlier position to restore.

An explicit placement discards both the reading point and any pending
correction. A measurement advances the reference block to the measured
layout. A second resize can arrive before the next hit test, and only
its own movement should count.

When the row width changes, keep the same fraction of the way through
a rewrapped paragraph. At a fixed width, new text can grow below the
reader. A diagram or display formula replaces its placeholder as a unit.
Track the stable host and hold its bottom when visible so the text below
stays in place. If the host fills the viewport, keep the same fraction
through it. See `timeline-reading-position.spec.ts`.

The engine receives an optional `ReadingReference`. It calls
`measureShift` only when the sampled row spans the viewport top and
its height has changed. `boundStraddleShift` limits the answer to the
row's own delta and rejects a non-finite value.

A scroller inside a row (an activity run's clip) moves the anchor within
its row with no scroll event on the timeline, which would read as growth
above the reading position. A scroll from a scroller that contains the
sampled anchor drops the anchor, and the next post-flush pass samples
afresh; dropping instead of re-sampling keeps a clip that chases its own
tail from costing a hit test per frame. A scroller beside the anchor (a
code block scrolled sideways, a textarea) leaves it in place. Coverage:
the clip, sideways and textarea cases in the same describe, and
`readRow` in `ao-tool-rows-more-helpers.ts`, which checks a row opens
downward from where it was clicked.

Controller-backed lists sample when `scrollHost.followsBottom()` is
false or a finger is on the scroller. During contact, measurement can
refresh the sample even while following. Standalone lists choose their
policy with `trackReadingAnchor`. Ownership is checked again at
measurement because follow can resume without a scroll event.

`resolveEngineCompensation` always shifts for head splices, warm-up,
reading, restoration and pauses. While following, a remeasurement can
instead pin to the bottom when all three conditions hold.

- The requested position is more than `AUTO_FOLLOW_BOTTOM_EPSILON_PX`
  above the bottom.
- The viewport is already within that band or the spring is idle.
- No structural append is waiting for its glide.

`applyEngineCompensation` checks for reader travel at the write. If
travel prevents a pin, the layout shift still applies. The ledger uses
the pre-layout `ScrollShiftMark` to account for any browser clamp.
`applyShift` translates the shown end by the content displacement and
rebases a running spring on the actual scroll position. A measurement
above the viewport therefore keeps the same reading row in view during
a glide.

Three sources of measurement corrections feed `pinnedRemeasureActive`.
A following viewport pins during these corrections.

- A redirect across a gap larger than the bottom band opens a 250ms
  **pinned-remeasure settle window**. Content deliveries do not extend it.
- Warm-up opens an 8s **cold-load settle window** for late initial
  measurements. Live content, a structural append or `skipWarmup` closes it.
- `installTimelineItems` advances `historyRevision` for main and scoped
  agent timelines. Before rendering the revision, `timelineReconciliation`
  takes a correction lease until the virtualizer measures the mounted
  rows and commits their geometry. Unchanged retained rows and rows
  entering the window participate. Replacement and unmount cancel the
  request. Live activity cannot retire this lease.

The `scroll.write` trace distinguishes `engine.compensation` and
`engine.anchorRedirect`. See `resolver.test.ts` for the decisions,
`scroll/index.svelte.test.ts` for the controller and
`compensationOutcome.browser.test.ts` for the rendered result.

## Live Content Animation

While following on a warm surface, content growth normally extends the
same chase. Rendering a highlight, image, diagram or streamed chunk can
all increase the measured height. The spring needs the target and elapsed
time, independent of what produced the pixels. Width reflow, layout
reconciliation, reduced motion and low power use instant placement.
Explicit geometry notifications distinguish ongoing output from idle
host layout so a composer resize can preserve an existing glide.

### Motion that is not a scroll write

A row promotion (a narration block leaving its activity run, see
[activity-runs.md](activity-runs.md#a-narration-block-leaves-the-run-on-the-spring))
changes two box heights per frame. It steps them with `SpringValue`, which
shares `SpringVelocity` with `SpringMotion`, so the boxes and the follow that
chases them move on one velocity law. The controller sees ordinary content
growth and needs no promotion-specific input.

### Liveness is a separate question

Each controller reads `lastLiveContentAt` for its own surface. A transcript
records the time when prose, reasoning, tool previews or results advance,
and when an append or reveal enters its loaded tail. A child agent has its
own transcript clock. Its work cannot keep the main timeline active.
Keeping the same running status does not renew the clock. A change to
that status can update the row and advance it.
An activity run reads the pane's clock while at the tail. Background task
output has its own append time. A snapshot starts without a stamp.
Zero is a valid timestamp at the page's time origin. Treating a quiet
load as an advance at zero would retire the cold-load window during
startup.

The controller treats an advance as live for 500 ms. Live output retires
the cold-load settle window and affects two motion decisions.

1. **The spring sentinel** (`spring.ts`). At the target, a live chase
   lets its velocity decay for up to `RETAIN_ANIMATION_DURATION_MS`
   after a target change. It keeps checking the sampled position while
   content is live. A clamp can change that position without a new
   target. The resolver's active-spring rules for shrink, overshoot
   and the idle deadband apply throughout this interval. A quiet
   stream lets the controller verify the final position and stop.
2. **The viewport path** (`notifyLiveContentMaybeGrew`). That entry
   point also carries *viewport* changes (the composer growing under a
   multi-line draft), where an instant pin is correct while the thread
   is idle. Liveness (or a pending structural append) is what
   distinguishes the two there, but only from rest. A chase already in
   flight absorbs the observation regardless of liveness
   (`absorbedByActiveSpring`, shared with the plain content path): both
   clocks are short (500ms hold / 250ms one-shot) and mid-chase
   retargets deliberately refresh neither, so a glide extended by async
   row settling (payload previews, highlight spans) outlives them while
   still animating. That is the tool-call boundary where a composer-rail
   resize used to land as an instant write over the running animation.
   Only a large overshoot (content collapsed out from under the
   viewport) still snaps through, matching the resolver's mid-spring
   threshold.

   The observer's zero-content-delta viewport samples enter this SAME
   path. Never add a separate instant-pin branch there: the send can
   already be gliding when the composer and viewport resize. A Windows
   dev trace showed the first 1px spring tick followed by a 205px instant
   viewport pin (2026-09-04). Idle keyboard/window resizing still pins;
   escaped and paused readers remain untouched.

   Viewport-only samples also classify their native scroll clamps as layout,
   even when a pause prevents an authored pin. Without that evidence, removing
   a compact reconnect banner during replay looked like reader input and
   canceled catch-up. The reconnect cases in `utils/scroll/index.svelte.test.ts`
   cover the clamp with and without a concurrent real wheel gesture.

Content growth can start another glide after any length of silence.

A structural append has a separate 250 ms window. It preserves the
displacement of a new row even when rows above it shrink by as much
or more. A pause or run collapse can defer the glide past the first
geometry delivery. An admitted item can also join a group without
changing its height. Expiry bounds the hint in that case. An activity
clip can call `markStructuralContentPending()` for a single append.

For a transcript, `markLiveAppend` in
`threadPaneScroll.svelte.ts` marks the append and stamps liveness
synchronously before the list flush. Three changes can expose new rows.

- `applyProviderItemUpserts` admits a row to this window. This includes
  a sent message and an edit-and-resend replacement. A pane displaying
  older history may receive the event without admitting the row.
- The reveal gate releases withheld rows already in `pane.items`.
- `syncRenderedFlushRows` moves a confirmed queued message from its
  preview to the tail by rewriting a row already in the list.

The list publishes a correction after the spacer and position commit.
If a head cut or a remeasurement above the viewport offsets new tail
content exactly, the total stays unchanged but the viewport can now be
short of the bottom. The controller resolves that distance with the
same pause, motion and reconciliation policy as a size change. Paging
and other geometry consumers only receive changed samples. Later row
growth arrives through measurement, including when a previously clipped
run grows. The pane schedules no second check.

Loading a thread's first slice is a restore. The pane skips append
handling while loading. The reveal gate only arms for rows still
present when it opens, and resets before a thread switch. The controller's
warm gate independently pins the post-restore settle.

A content width change over 2 px opens a 250 ms reflow window.
While following, the controller pins height corrections during that
window. A diagram can finish rendering later, or a disclosure can lift
its cap a frame after wrapping. Both arrive at the new width. A real
append during the window can therefore pin too. This keeps the bottom
still during a continuous resize. The window affects content delivery.
The [engine compensation decision](#engine-compensation-routing) uses
the current gap, follow state, chase and append hint independently.

Negative content deltas usually sync-pin when the user intends to stick,
but a small negative correction during an active spring is absorbed by
the spring so estimate/correct row measurement pairs do not snap the
viewport. Width-driven shrink corrections and large overshoots still
snap immediately.

Fractional scaling can make the measured bottom alternate by one or two
pixels. At rest, `resolveContentDelivery` skips a pin within
`IDLE_REPIN_DEADBAND_PX` of the target. The distance to the target
accumulates across small updates, so real growth still moves the reader.
An active spring continues through small corrections. See
[settle flicker](settle-flicker-analysis.md).

## The Print Doctrine

The transcript renders like print: rows are static ink, and the only
things that move are the page under the reader and the text still being
written. Concretely, exactly two motion owners exist inside the timeline
scroller:

1. **The scroll controller's glide** (`utils/scroll/`) animates the
   scroll offset only. Rows never move relative to the content; the
   viewport moves over them.
2. **The streaming line-slide** (`TailClampedText`'s inverted translateY,
   drained by a rAF tracker — `tailSlide.ts`) is the one in-content
   animation, on the one region that is genuinely in motion: the line
   being streamed. The slide drains each gap up to the reveal smoother's
   stall bound (`MAX_REVEAL_TICK_DT_MS`, `SLIDE_MAX_CATCHUP_FRAMES`), the
   elapsed time the reveal lands text for, so the lines keep pace with
   the text under any pattern of paint gaps, and after a stalled frame
   the slide and the reveal recover together, three frames' worth on the
   first paint, while the spring resumes at its own pace.
   The slide's pending offset is capped at `SLIDE_MAX_WINDOWS` clamp
   windows, the bound on how far the visible text moves in one frame
   (the drain's share of the cap), and at the content above the box; the
   tail window and the live text window retain the clamp plus that many
   windows of lines (`TAIL_WINDOW_KEEP_LINES`), so a cut never removes a
   line the slide has yet to show.

Everything else is still ink. No CSS transitions (the app.css timeline
kill rule zeroes them, per the chat guide's
[rows and transcript identity](../../frontend/src/lib/components/chat/AGENTS.md#rows-and-transcript-identity)),
no Svelte `transition:`/`in:`/`out:`/`animate:` directives
(`timelineAnimationDirectives.test.ts`), and no keyframe animation on
row content that moves anything but light
(`timelineKeyframeAnimations.test.ts`). The guards make the wrong thing
inert or loud rather than relying on review memory.

"Moves anything but light" is the keyframe rule, and it was briefly
wider. `1633dcea` banned keyframe animations from the scroller
outright, on the theory that any Animation object licenses the
compositor to present before raster lands, and disarmed `animate-pulse`
app-wide to satisfy it. Measurement (below) kept the hazard and killed
the scoping, so that ban bought no quiet frame and charged ~28
whole-document repaints/sec of inline style writes for it. What survives
is the doctrine's own rule: a row may fade, never move. `opacity` adds no
second motion owner and no geometry for the controller's compensation to
fight, so it is the one property allowed, and the guard reads the
`@keyframes` bodies in `app.css` to enforce it. A transform, a size, an
inset: each is a third motion owner and fails the build.

The ambient indicators are all CSS animations on compositable
properties, phase-locked to wall clock by `utils/ambientPhase.ts`:
`ambient-pulse`, `ambient-led`, `ambient-spin`, `working-sprite-run`.
All four are stepped, which is a separate rule with its own incident
(2026-07-04: one smoothly pulsing 6px dot was a standing 165
presents/sec client that stuttered *other applications*) and its own
check in the same file, run over `app.css` rather than over this
directory, because that hazard is document-wide.

The status ring's non-compositable shadow uses `ambientTicker.ts` instead.
When no glow is present, its wake observer inspects only changed classes and
inserted subtrees for glow consumers. Unrelated streaming leaves the timer
suspended; waking on every mutation restarted eight document scans a second
as long answers grew. A real consumer still receives its first write in the
same mutation checkpoint, with the existing stepped waveform unchanged.

One in-scroller-adjacent animation is allowlisted rather than removed:
`MessageTimeline`'s explicit-jump landing flash is an overlay on the
NON-SCROLLING wrapper, a sibling after the scroller in source order,
placed there deliberately so no row gains an animation. A jump is an
instant teleport, not a compensated move.

The guards do not yet cover everything the doctrine claims, because both
walks cover `components/chat/` and the hazard is the scroller's DOM
subtree. Known in-scroller animations outside them, kept deliberately
pending a product call: the `animate-spin` loading ring on
`primitives/Button` (load-older/newer, the message editor's working
state, plan-card expansion: a *transform* animation, so a straight
violation of the fade-never-move rule, and live during exactly the
head-splice compensation commits load paging performs). Removing or
converting it (e.g. to the ticker-driven `SteppedSpinner`) changes
visible behavior, so it is a decision, not a cleanup. `lib/markdown/render/`
is the other subtree the walks miss; it carries no animation or transition
today, and the popovers that used to (`transition:scale|global` on
click-gated dialogs) were deleted with the rest of the library chrome.
(A third exception, the
user-message jump-target glow, turned out to be dead code. Its only
producer died with `DiffPanelDrawer` in the review-pane redesign, and
the whole flash mechanism was removed rather than left dormant.)

This is not an aesthetic preference. Two motion owners on the same
pixels fight, and the compositor makes the fight visible: the browser
has no reason to draw until raster lands, *unless an animation is
active*, which drives a begin-frame every vsync, so it draws on the
frame deadline whether or not the tiles are ready.

That wording was corrected on 2026-08-24 against measurement
(`scripts/perfprobe/present-policy-arms.mjs`; ledger entry in the
perf-investigation skill). This document previously said an animation
flips the scheduler to *smoothness-priority*. It does not:
`tree_priority` never leaves `SAME_PRIORITY_FOR_BOTH_TREES` while
animations run, because that mode is driven by pinch and active
compositor scroll, not by CSS animations. The conclusion held, the named
mechanism did not.

Two properties of the real mechanism do not match how a
"no animation objects in the scroller" rule would be scoped:

- **It is binary, not proportional.** One animation and thirty measure
  the same (20 / 15 / 17 / 17 draws landing during outstanding raster at
  1 / 3 / 14 / 30 animating elements, against 3 with none). The only
  meaningful state is zero, so removing *some* animations from a window
  buys nothing.
- **It is document-wide, not scroller-scoped.** An animation outside the
  scroller scores the same as one inside (18 vs 23). "It mounts outside
  the scroller" is therefore not, on its own, a safety argument, though
  it remains a correct statement about where a component renders.

Zero is unreachable here and that settles it. The working sprite, the
LED chase and the stepped spinner run through every working turn, and
`TailClampedText`'s line-slide runs continuously through streaming. All
four are wanted, and the last is one of the two permitted owners. So the
counting rule was chasing a state the app never enters, which is why the
guard now enforces the motion rule instead. What still narrows the
window is keeping *fresh raster* out of the compensating commit, which
is what the transition kill rule does: a decorative transition on a row
does not merely exist during the toggle, it repaints during it.

Caveat before quoting the numbers: headless, `SoftwareRenderer`, one
raster thread. The arm-to-arm comparison is the result; the absolute
counts are not. The
timeline's core moves are compensated viewport-space moves (bottom-held
toggles, prune shifts, head splices): rows that stay screen-stationary
while their tiles all invalidate at once. Under the default policy that
is invisible; with any animation active in the same commit it is a
checkerboard where text used to be (the 2026-08-17 expand flicker: a
chevron rotate, a fade, and browser-re-dispatched hover transitions were
enough). The two permitted owners are bounded by construction: a scroll
glide changes only `scrollTop` and does not also mutate row geometry, and
the line-slide animates a small clip whose tiles the same commit just
painted.

The doctrine also explains this document's recurring shape: every
mechanism above (bottom-held transactions, engine compensation routing,
the reveal queue's paced drain, the idle re-pin deadband) exists to make
discrete content changes land as either *zero visible motion* or *one
controller-owned glide*. When adding polish to a row, the question is
never "does this animation look nice" but "which of the two owners does
this motion belong to". If the answer is neither, it renders as
print: instant, settled, already there.

## Layout Rules

`ChatView.svelte` positions the composer and live-turn UI as an absolute
overlay. A `--composer-height` CSS variable drives `scrollEl`
`padding-bottom`, keeping composer growth from changing the scroll
surface's `clientHeight`. The variable is inherited, so the timeline's
content wrapper pins it to `0px`: a composer resize restyles the scroller,
the nav rail and the scroll-to-bottom button, which read it, and none of
the mounted rows.

During an Android keyboard pull, the entire chat column tracks the
keyboard edge so the WebView's temporary full height cannot clamp the
reader's scroll position.

The composer ResizeObserver writes `--composer-height` directly before
observing `'composer-geometry'` on the scroll controller. Waiting for
Svelte's microtask flush would pin against stale layout. Idle composer
geometry pins before paint like a `'content'` observation. While the live
content hold is active or a chase is still in flight, the spring keeps
following the moving bottom.

On a direct send, `ChatView` reserves the submitted composer's height until
the send settles. The next draft can grow and shrink above this minimum.
With animation enabled, the reservation lasts through the first layout of
the incoming row. Releasing it against the virtualizer's estimate can
clamp the scroller backwards. Instant pinning releases it on confirmation
so the pin uses the final padding.

Desktop keeps one row of clearance above the draft when the activity
strip closes. Compact returns that space to the conversation. Turn
completion can arrive before the last queued row reaches the timeline.
The controls close immediately, but the empty row stays through delivery.
During a paced reveal, the compact spacer can leave when the measured
distance to the bottom still covers its height on the next glide frame.
With less room or instant pinning, it leaves once the reveal drains.
Both the strip and the submitted draft use `releaseAfterRowLayout` for
the final layout when no reveal remains.

`overflow-anchor: none` belongs on the outer scroll container (and is
also set on the virtualizer's spacer). Browser scroll anchoring otherwise
fights the virtualizer's corrections and the controller's sync-pin.

`.pane-scroll-surface` suppresses the native gutter and uses
`will-change: scroll-position` to keep the scroll layer composited.
`ListViewport.svelte` uses `.list-scroll-surface` for measured lists
whose rows rewrap when a native scrollbar appears. Both use a sibling
`OverlayScrollbar` that takes no layout width. The list publishes
geometry after measurement. Standalone surfaces pass the same host to
`ListViewport` and the list. Use `onGeometry` for paging and sticky headings.
The footer observer also watches the viewport while the list is absent.
Hidden bars sample on reveal.
A pointer press uses the displayed thumb for hit testing and the
restored range for the resulting drag or page. The pane divider and the
adjacent track share `--pane-divider-inset` so their pointer targets
meet without overlapping. Compact panes have no divider.

Activity rows share a column with the surrounding prose. An inset for a
native gutter would break that alignment. See
[Nested scrollers](#the-activity-run-a-nested-scroller-with-the-panes-physics).

Desktop transport banners overlay without resizing the scroll surface.
Compact transport banners occupy a row while visible so the only Back control
stays reachable during an outage; normal viewport-resize handling preserves
the timeline's follow/escape intent. No space is reserved while healthy. The
compact row appears and goes without a fade: a fading row would keep its
height after its state ended and move live content under a pressed pointer.
A tap's click is hit-tested after its release, so a press on the compact
list or the compact thread header while the row shows keeps the row's height
until that click, or until the press ends without one (`utils/tapHold.ts`).

## Nested Scrollers And Gesture Attribution

Rows may own scrollable bodies (command output, subagent children,
wait-group children, tool-result patches, payload bodies). Wheel and
touch events bubble, so without help the outer intent machine cannot
tell a gesture aimed at the pane from one a nested box just absorbed,
and treating the latter as "the user left the bottom" broke follow while
the outer pane had not moved at all.

Every such box opts in with the `nestedScroll` action
(`utils/scroll/wheelAttribution.ts`), enforced statically for all scrollable
transcript containers under `components/chat/` by
`scrollContracts.static.test.ts`. On the start of a wheel or touch gesture,
the intent machine walks `event.target` up to its own scroll element: if a
registered nested scroller can move in that direction, it owns the gesture
session (`owner: 'below'`), including elastic rubber-band past its own edge
while the outer scroller stays stationary (on both scrollable and short
non-scrollable outer windows). If the outer scroller actually moves in that
direction (in either wheel-before-scroll or WebKit scroll-before-wheel order),
or a fresh gesture starts at the nested scroller's edge (after the 160ms wheel
session gap, or on a new touch sequence after `touchstart`/`touchend`/
`touchcancel`), ownership transfers to the outer machine (`owner: 'self'`).
An input in the other direction (a trackpad's rebound, a finger reversing as
it lifts) settles a nested-owned session before replacing it: outer travel
that session already chained is still the reader's. A scrolling
key (`PageUp`, `PageDown`, `ArrowUp`, `ArrowDown`, `Home`, `End`, `Space`,
`Shift+Space`) uses the same registry walk from its target. Nested boxes keep
the default `overscroll-behavior` rather than `contain` so deliberate chaining
after hitting a nested edge can still reach the outer pane.

A registry, not a computed-style measurement: wheel handling runs while layout
is dirty mid-stream, so `getComputedStyle` over every ancestor of every
wheel event would force reflows at gesture rate. Geometry reads stay
confined to explicitly marked elements, usually zero or one per gesture.

The same helper serves nested controllers: an inner controller passes its
own clip as the boundary, so a command-output box inside an activity run
attributes correctly against both levels.

Adding a new scrollable row body means adding `use:nestedScroll` to it.
Contract: [`scroll-contracts.md`](scroll-contracts.md) C7.

Capture also sees descendant scrolls. Only the target's owner attributes
movement. The outer list invalidates its reading reference if a nested
body scrolls inside the sampled row.

### The activity run: a nested scroller with the pane's physics

Most nested bodies are inert boxes. An activity run's clip is not: the run
holding the live tail gets its own `createUseStickToBottomController`, same
spring as the pane, so streaming activity chases inside
the cap while the prose above it stays put. Rules that matter from the outer
side ([`activity-runs.md`](activity-runs.md) has the rest):

- **Only the tail run**, the newest REVEALED run (`node.atTail`), not the
  `live` one: `live` ends the moment closing prose arrives behind the reveal
  gate, and keying the controller there cancelled a glide the reader was
  watching (the 2026-08-19 in-run jump). Historical runs are plain
  `overflow-y: auto` with a restored `scrollTop`; a controller per run in the
  buffer would be a spring, an observer set, and intent listeners each for
  physics one of them can use.
- A displaced run retains its controller until its inner chase finishes or
  the reader escapes. Selection pauses carry no retirement deadline, and
  later prose cannot keep the old run's arrival sentinel alive. Teardown
  transfers current follow intent without writing a new position. Tail
  return reuses the controller; collapse/unmount disposes it. Regression:
  `activityRunTailHandoff.browser.test.ts`.
- **The clip's outer height changes only on explicit events** (growth toward
  the cap, item expansion, a collapse toggle), never from inner streaming.
  That is what keeps the outer engine quiet, and it keeps `rowDelta === 0` for
  the straddling row during inner scrolling, so the reading-anchor measurer
  never sees inner movement.
- **The nested controller observes the clip and its content together.**
  Viewport changes refresh the cached range independently of row growth.
  The pane controller remains attached to the outer timeline.
- **Inner scroll position lives in the per-pane registry**, keyed by the
  registry-assigned `runId`, so a run the reader scrolled inside does not snap
  back to its tail every time the virtualizer evicts its row.
- **The clip's native scrollbar is suppressed to zero width** and the
  affordance is a `components/shared/OverlayScrollbar.svelte` in the column's
  padding. A gutter cannot be used inside the centered column, because it would
  inset the run's rows off the rail the run draws, and a bar that takes width would
  re-wrap the run's text every time it appeared. The consequence for this
  package: `offsetWidth - clientWidth === 0`, so `intent.ts`'s geometric
  scrollbar-drag test can never fire for the clip, and the overlay thumb
  reports its own gesture. Press escapes and release at the bottom resumes
  follow. The original control owns the drag through release.

## Row And Payload State

Virtualized rows can remount at any time. User-visible row state that must
survive remount lives on `ThreadPane` registries keyed by item id,
payload id, or subagent group key. Loaded payload bytes live in the
byte-bounded module cache in `payloadDataCache.ts`.

Measured row heights ARE replayed across thread switches, and across an
app restart, under a per-row validity model (`utils/virtual/priors.ts`).
The `{#key pane.threadId}` block remounts the `<TimelineVirtualizer>` on
every switch, so without a replay it re-runs the full estimate→measure
cascade. That is the thread-switch flicker, identical for cached and
uncached threads because the item cache avoids the *fetch*, not the
*remeasure*.
The priors replay makes the mount start at the already-measured total:
the engine's `RowEstimate` resolves each unmeasured row from the previous
visit's persisted measurement (falling back per-row to the kind-height
table, then the flat default), and the per-row ResizeObserver's first
delivery matches the estimated size, so `applyMeasurements` no-ops it.
Zero re-render, zero scroll jump.

Priors are keyed by a **per-row content signature** (`nodeSignature` in
`utils/timelineStructureSignature.ts`: id, status, `summary.length`,
`updatedAt` for a leaf; key + member count for a group), not by
position, and per **geometry**. A leaf signs the row the store holds now
(`pane.getItemById`), never `node.item`: the projection re-mints nodes
only on a structural change, so after a streaming row settles the node
still carries the streaming-era Item while the rendered height is the
settled one. Each thread's `SizePriorsEntry` is
`{ byGeometry: Map<geometryKey, { expansionSig, rows: Map<sig, px> }> }`.
The geometry key is `sizePriorsGeometryKey`'s
`<rounded content width>|<typography signature>` — the two inputs that
rescale a row at unchanged content. Width is the wrap point; the
typography signature (`typographySignature` in
`stores/settings.svelte.ts`) is the one list of display settings that
change a row's height at a fixed wrap point: `fontSize` (root font scale
on `<html>`), `sansFont` and `monoFont` (typeface metrics), and
`collapseDiffPreviews` and `diffWordWrap` (default diff-card expansion
and tool-result wrapping). **expansionSig**
(`pane.expansionSignature()`, non-default subagent/diff/payload
expansion) then gates the bucket the geometry selected. A geometry with
no bucket, or a bucket whose expansionSig disagrees, refuses every row it
would have supplied, degrading the mount to the kind/flat estimate chain,
same as a cold first visit. Keeping the geometries apart is what makes
the common reading patterns replay at all: two panes of different widths,
a sidebar toggle, a split or unsplit, a window resize, and a font-size or
typeface change all move the heights a mount should start from. The
bucket map is an LRU bounded by `MAX_BUCKETS_PER_THREAD` (3, in
`priors.ts`) with the most recently captured geometry last, so recurring
geometries survive and a drag-resize's or font-step run of intermediate
ones keeps only its latest. The per-row signature gates each row
independently within a valid bucket: a row whose content changed simply
misses on its own map key, without invalidating its still-valid siblings.
This replaced an earlier design that keyed ONE positional
`sizes: number[]` snapshot against a **whole-window** structure
signature (the newline-join of every loaded row's signature), a key
that a fresh app boot's small initial window essentially never matched
against a full session window of hundreds of streamed/paged rows, so
restart replay was effectively dead. The per-row map fixes that: a boot
window's rows are a *suffix* of a larger captured window, and each one
resolves independently. A new height-affecting display setting is added
to `typographySignature` and nowhere else; a partial list would replay
wrong heights for whatever it omitted. Row-UI state is reset to default
on every switch
(`rowUiState.clear()`), so at restore time the expansion signature is the
default one, which is exactly why a thread that was idle-at-default
replays cleanly and a thread that had something expanded (taller rows) is
correctly refused.

Bucket selection and the expansion check are deliberately **lazy-once**,
not eager: `resolveRowEstimateOnThreadEdge` (`timelineSizePriors.svelte.ts`)
runs in `$effect.pre` before the virtualizer remounts, and on a fresh app
boot the scroll surface has not been laid out yet. An eager check would
read width 0 and spuriously refuse every restart replay. The check
instead runs on the first `RowEstimate.at()` call and is memoized for
the rest of that mount. Even at first use the width can still
legitimately read 0: the width signal is RO-only (async by the
one-source rule in `scrollSurfaceWidth.ts`), while the engine's first
`at()` calls run synchronously when the virtualizer mounts with data.
On boot, whichever lands first is a machine-speed race. Width 0
therefore means "layout hasn't reported yet", not a real wrap point,
and the check takes the **most recently captured bucket** in that case
(latched, so every row in the mount resolves consistently): window
geometry restores across restarts, so the last width the reader saw is
almost always the one about to be reported, and a genuine mismatch is
corrected by the per-row ResizeObserver behind the warm-up gate instead
of guaranteeing a full cascade. The typography half of the key has no
such race — it is a synchronous settings read — so a display-setting
change is an exact bucket miss everywhere except this width-0 path,
where there is no reported geometry to match in the first place. The
trace value for a geometry miss is `width-mismatch`; the name predates
the typography half of the key and is kept stable for readers comparing
traces across runs.

`setThreadSizePriors` REPLACES the captured geometry's bucket wholesale on
every capture rather than merging row-by-row, and leaves the thread's
other geometry buckets untouched: streaming rows carry
`updatedAt`/`summary.length` in their signature, so a row's key changes
on every append, and merging would accumulate dead signatures forever.
A wholesale replace self-cleans that for free. The whole thread entry,
every bucket, is what reaches the storage adapter, so one thread is
still one persisted value.

The scroll handler saves the reading position without copying row sizes.
Native `scrollend` can fire once per frame of an animated follow. The
quiet-work pass refreshes the size cache after motion, and the rising
edge of `stick.isWarm` captures settled measurements even without any
scroll. Both skip a scan if the total size is unchanged. Thread switch
and unmount capture unconditionally because content signatures can
change without changing the total.

The in-memory store is a bounded LRU (memory: ~one float per loaded row
per geometry bucket per recent thread), a WORKING SET over a persistent
backing store, not the store itself. `utils/virtual/priorsStorage.ts` is a
localStorage-backed adapter (installed at module scope of
`timelineSizePriors.svelte.ts`, so it is active before any pane mounts)
that makes priors survive an app restart: writes are debounced (~1s,
coalesced per thread) and flushed early on `pagehide`/hidden
`visibilitychange`; reads lazily hydrate a memory miss. A 50-thread
storage cap and 50-thread in-memory cap both evict LRU-oldest. A memory
eviction never touches the persistent store (the thread's priors are
still on disk and rehydrate on its next visit); only an explicit
`clearThreadSizePriors` (thread deletion, item mutation, same-thread
reswitch, via `threadSwitchLoad.svelte.ts`'s `dropCachedWindow` and
`threads.svelte.ts removeThread`) deletes
from storage too. Storage failures (quota, corrupt JSON from a stale
schema version or a hand-edited profile) warn once and degrade to
"priors don't persist this session" rather than throwing. None of this
violates the visible-thread memory budget or touches SQLite. It is
still a session-scoped cache in memory, just one that can rehydrate
itself from disk. Kind estimates for priors-miss rows are **floors, not
averages** (`ROW_KIND_ESTIMATE_PX` in
`components/chat/timelineSizePriors.svelte.ts`): an estimate above a
row's real height shrinks `totalSize` on first measurement (a scrollbar
dip plus a synchronous browser `scrollTop` clamp at exact bottom), while
an undershoot only grows `totalSize`, absorbed invisibly by
remeasure-above compensation at the cost of a few extra transiently
mounted rows on a cold switch.

There is deliberately NO per-row min-height floor system. An earlier
per-pane row-geometry reservation (row-key + signature + width height cache
applied as a temporary `min-height` on remount) was deleted post-`f42dc6e6`:
a capture experiment on the scroll-away/return remount path (run in the
virtua era, with its manual-scroll marking patch and fractional height
caching in place) showed floors-OFF outcome-identical to floors-ON (zero
scrollHeight dips, zero scrollTop reversals, identical unmount batches,
clean bottom landings). See
[`scroll-rearchitecture-plan.md`](scroll-rearchitecture-plan.md) §3.
Async-short remount content is bridged at the content layer (streamdown
mermaid/math rendered-height caches; the media blob cache behind forge
attachments and local images, whose settled bytes at the image's last
display tier (`stores/imageTiers.ts`) a remount reads synchronously; the
`<img>` carries the original's pixel size whichever tier is painted, so its
box is reserved in the frame it mounts and a sharper tier never changes it;
a local image is keyed by the file it names, and a relative path names it
in the workspace its row recorded at settle (`items.meta.authoredWorkspace`),
so a thread whose workspace moves under its mounted rows keeps the images
it painted),
and `remountReturn.browser.test.ts`,
`e2e/tests/local-image-pane-stability.spec.ts` and
`e2e/tests/worktree-entry-image-stability.spec.ts` pin the outcomes. Two pieces
survive the deletion:

- The scroll surface width signal: the **content-box** width, observed
  asynchronously through `observeScrollSurfaceContentWidth`
  (`scrollSurfaceWidth.ts`), feeds the width half of the priors geometry
  key, and is never a synchronous or border-box read
  (`getBoundingClientRect`, `clientWidth`). A second, disagreeing width
  source turns the width signal into a self-sustaining oscillation that
  re-renders every row at idle (CPU/heap-churn incident 2026-06-26,
  commit `a5a5d032`).
- Margin containment: the `[data-row-geometry-content]` row wrapper and the
  app.css `display: flow-root` rule (commit `4b3759a1`), independent of the
  floors; see [`settle-flicker-analysis.md`](settle-flicker-analysis.md).
  The virtualizer's per-row ResizeObserver measures content-box height, so
  the contract is what keeps measured height and visual extent in
  agreement.

Rows inside the transcript should keep their shell stable after first
render. Add details inside reserved slots; do not append completion-only
history rows or late adornments that change row geometry.

## Search

Cross-thread search (`search.messages`, mod+shift+f) goes through the
`MessageSearch` dialog and the `SearchThreadMessages` binding. Browser find
only sees mounted virtual rows and is not a complete search surface.

Find inside one pane (`find.in-pane`, mod+f) is that pane's find bar, never
the dialog. A pane body registers a provider (`stores/paneFind.svelte.ts`)
while it is mounted; the command opens the target pane's bar: the focused
layout pane, or under compact the pane on the thread screen, since opening a
companion leaves focus on its source. In a pane with find regions it is the
target region's bar, and in a pane whose thread terminal holds its focus,
the active terminal tab's
([panes guide](../../frontend/src/lib/components/panes/AGENTS.md#find)). It is disabled for a pane with no
provider or under an overlay (`overlayOpen`, the airspace registry,
palette included; the palette's own list leaves the palette out through
`overlayBesidePalette` because its command runs after it closes). Escape
(`find.close`) closes the target's bar from the transcript, the composer
or the bar's own input before it can interrupt a turn; the bar has no
Escape handling of its own beyond an IME composition's. Back closes the
target's bar after any overlay above it, so a find off screen is never
Back's rung. A pane's find state is dropped when the pane
leaves the layout.

A pane that renders a thread timeline uses `stores/threadFind.svelte.ts`:
`SearchThreadItems` and `SearchTimelineItems` return the candidate rows of the transcript the pane
shows (main top-level rows, or an agent scope's direct children) in
document order, walking the timeline arms on the call's context. A
candidate's stored candidate text (`items.find_text`,
`internal/store/find_candidate.go`) holds the query's loose form, or
matches every query for a row whose Markdown the store cannot read as the
frontend does; a candidate may hold no match, and a row that holds one is
always a candidate. The pane counts a candidate's matches in its find text, the
text its renderer marks `data-find-text` and the highlighter paints, by
the find rule over the projection beside each row renderer
(`chat/threadFindText.ts`), so the count and the paint read the same
text. An agent message row's find text is its headline, the first line the
row shows (`agent-message-first-line`); its expanded body is not searched.
The store's candidate holds the same headline: the served facts' headline
(`agentmeta.Headlines`), and for a row without facts its first line
(`agentmeta.FirstLine`, white space as Go's `unicode.IsSpace` reads it,
which `firstLineOf` in `utils/agentMessage.ts` matches).
`threadFindText.browser.test.ts` holds each kind's projection to
its render, and `findCandidateVectors.json` holds the store's candidates
to the projections. An answer stopped at its limit shows the count with a
`+`. One read is in flight per layout pane
(`paneFindReads`), across body remounts: a newer query or an invalidation
waits behind it and replaces any other waiting read, and a close drops
it. An answer applies only for its query, transcript, owner and switch
generation; a change of transcript, owner or generation drops the hits and
searches again. The window's `searchRevision` (any summary change, streaming
deltas included) drives a rate-bounded re-read. While a find is open it
calls `watchSearchableEvents`, and the window also counts upserts, deltas,
patches and removals of its thread or scope that it refuses or does not
hold, retaining none of them. A re-read passes the last answer's `since`,
and the store re-reads only the rows whose `rev` passed it
(`idx_items_thread_rev`); it answers in full after a delete or move (the
thread's `history_epoch`), an import change, a capped answer, or more
changed rows than the limit. A re-read updates the count and the current
hit without moving the view.

A new query starts at the first hit at or below the reading position
recorded in the pane's scroll snapshot, else the last; it moves only when
that row is off screen. Steps wrap and always move. Every move is the pane's
scroll-to-item request with `mark` and the find as its `owner`;
`MessageTimeline` lands it through the explicit-jump session (load until
item, then the landing flash). A replaced query or a close withdraws it
(`withdrawScrollToItem`): an untaken request is dropped, and a taken one
whose navigation is still current is superseded by a newer navigation, so a
lookup still loading lands nowhere. The navigation's liveness reaches
`loadUntilItem(itemId, live)`, so its window slice and any run members it
fetches are not committed once it ends. Its paging claims
(`loadingOlder`, `loadingNewer`) go when it ends or is superseded, not
when its request settles: the timeline calls `releaseEndedNavigation` at
every navigation end, and a newer page load or cut releases them too, so
the window pages again while the request is still out. A newer claim is
never released by an older navigation. Matches in mounted rows' find
text paint through `utils/findHighlights.ts`.

A hit goes through `navigateToThreadItem(pane, threadId, itemId)`
(`stores/threadItemNavigation.ts`). A pane that shows another thread by then
is left alone. A top-level row becomes the pane's scroll-to-item request. A
subagent row never loads in a history window (windows hold top-level rows
only), so the hit opens the agent pane at its launch trail with an item
request bound to that scope (`openAtItem`).

Both requests are taken once. The pane's request carries the switch
generation it was made under, and a switch, forced reload or clear drops it;
`MessageTimeline` takes it (`takeScrollToItemRequest`) once the pane is not
loading, so a remount cannot replay it. Only the view of the scope an agent
request names can take it (`takeItemRequest`), and a scope change drops it.
A settled scope with no rows ends the jump with the "no longer in this
thread" notice.

`scrollToItem` in `timelineRestore.svelte.ts` runs the jump:

1. `loadUntilItem` claims the window. It supersedes every page in flight and
   holds both paging edges for its lookup, so automatic paging and recovery
   wait for it. A row the loaded window shows (`windowHolds`: held and inside
   the paging edges) costs no backend call. A lookup a window cut superseded
   is repeated while the jump still owns the viewport, at most
   `JUMP_LOOKUP_ATTEMPTS` times.
2. `resolveVisibleTimelineNode` finds the node that shows the row: its own,
   the launch that folds it, or, for a background-command bell the
   notification filter hides, the completion or call that covers it
   (`notificationCoverIds`). A row inside an activity run expands and
   re-windows the run (`revealActivityRunItem`). A row the reveal gate still
   withholds lands on the reveal frontier.
3. The navigation claims the viewport at the write, escapes bottom
   follow, and centers the row with `listRef.scrollToIndex(index,
   { align: 'center' })`.

A pending navigation and a layout hold have separate lifetimes. A hold (a run
collapse's bottom restore) never cancels a jump, and the jump's write ends
every hold. A newer navigation, a switch, or reader input on the scroller
(`noteReaderGesture`) ends a pending jump silently. Every jump ends with one
outcome, traced as `timeline.jump`: `issued` and `withheld` land; `missing`
tells the reader the row is gone; `failed` was already reported by the
window; `unresolved` means a loaded row no node shows, which is a defect, so
it toasts "Could not show that message" and reports a diagnostic.

## Diagnostics

The spring's real-DOM regression tier includes
`sendViewport.browser.test.ts` (composer/viewport resize during send),
`grid.browser.test.ts` (engine scaling), and `springGrid.browser.test.ts`
(motion under controlled refresh clocks). In a macOS login session, run
`make netns-tool` then `cd frontend && ../bin/ao-netns pnpm run check:native-scroll`.
The native harness compares the streaming controller and direct placement
of each sample in the same WKWebView's presentation layers. It injects
AppKit scroll and momentum events during a spring frame, a static list
prepend and a late index correction. Each must preserve the entire swipe.
A final gesture delays wheel delivery to the controller across a layout update.
The presented position must never reverse before follow stops.
`motion.test.ts` independently records expected positions
through a retarget at 60 and 120 Hz. Pair those with a native visible
send that collapses a multiline composer, plus zoom/display-scale changes,
reduced motion, idle keyboard pinning and user escape during the glide.
Validate physical macOS/Android and high-refresh displays separately; browser
clock injection cannot certify their paint or presentation behavior. Check
the device's `prefers-reduced-motion` setting when a glide is absent.
For active-load measurement, follow
[the harness measurement guidance](agent-harness.md#choosing-a-performance-measurement).

Scroll bugs are usually second-order interactions between controller
flags, row measurement, and browser layout. Reproduce with
`make dev DEBUG=1`, then inspect `window.__agentOverflowUiTrace.dump()` or
`.filePath()`.

The trace surface has two tiers (Makefile: `UI_TRACE`, `UI_ORACLES`;
`DEBUG=1` enables both). `UI_TRACE=1` alone is the light tier (event
traces plus the spring chase telemetry below), cheap enough to measure
production-representative frame cadence (`make build-wsl UI_TRACE=1`
builds the minified bundle with only this tier). `UI_ORACLES=1` adds the
standing regression oracles (`timeline.row.resize`,
`timeline.margin.diverge`, `timeline.reasoning.tailJump`, each an extra
per-row ResizeObserver plus a subtree MutationObserver) and the
throttled DOM snapshot walks (`timeline.dom` / `chat.dom` /
`plan-sidebar.dom`), which are the expensive part of the surface during
streaming.

Useful trace records:

- `scroll.spring.ticks` is the per-tick record of a chase, flushed in
  chunks of 512 ticks keyed by `chaseId` (shared with the chase summary): `frame` (frame timestamp
  delta, tenths of a millisecond; holes are multiples of `periodMs`),
  `late` (callback time after that timestamp, tenths), `step` (grid quanta
  the scroller moved) and `flags` (1 target changed, 2 wrote, 4
  foreign-clock fallback, 8 parked). This is the record that shows a
  chunky glide: uneven pixel rhythm, dropped frames and late callbacks
  are all visible per tick. `scripts/uitrace/chase-ticks.mjs` replays it
  from a bookmark.
- `scroll.spring.chase` is one summary per spring chase (emitted at
  cancel; chases under 3 ticks are skipped unless they paused for a
  selection): cadence totals from `glideMeter.ts` (`periodMs`,
  `droppedFrames`, `maxHoleFrames`, `lateTicks`, `unevenWrites`,
  `stepJumps`, `fallbackTicks`), tick counts (write / sentinel / `selectionPausedTicks`,
  the frames that re-armed without moving because a selection drag
  crossed the element), a frame-gap histogram (`gapBuckets`, bounds
  `[<9, 9–13, 13–18, 18–26, 26–42, >42]` ms, per
  `CHASE_GAP_BUCKET_BOUNDS_MS`), `maxGapMs`, catch-up clamp count
  (`catchupClamps`), chase-distance snaps (`distanceJumps`, whose field
  name predates the rename; it now counts the `spring.catchupSnap`
  write that, after an observed rAF discontinuity, snaps fully to the
  target instead of animating any of the frozen-tab
  backlog), target changes, sentinel entries
  (stop/restart cycles), long-task count/duration during the chase
  (Chromium `longtask` observer; absent under WebKit), and
  `refusedWrites` (write attempts the element swallowed outright, a
  subset of `writeTicks`, where nonzero means the write-refusal guard
  below was in play). This, not the 1-in-12 sampled `spring.tick`
  spacing, is how to judge whether a chase actually dropped frames; see the
  telemetry footgun note in
  [`settle-flicker-analysis.md`](settle-flicker-analysis.md).
- A harness session tracks cadence from the start of each chase. Its
  `glide` meter counts a chase once if it ticks during the run. A tick
  uses the chase's established frame period, even when the run starts
  mid-chase. Only ticks during the run contribute to its totals and
  longest hole. Ordinary sessions collect cadence only for traced chases.
- `scroll.writeRefusal` records that the spring's write-refusal guard
  latched, healed, or was abandoned (`phase`, where 'abandoned' means the
  chase was cancelled while still latched, so no heal was ever observed), with
  element diagnostics (computed `overflowY` / `scrollBehavior` /
  `display` / `position`, `connected`, `surface`, geometry) and the
  wedge's shape (`consecutiveRefusals`, `wedgeMs`). Background
  (bug-report-20260818T003129Z): an ActivityRun clip spent 227s as a
  non-scroll-container (real geometry, every scrollTop write read back
  0) while its content streamed; the spring's simulated position
  coasted to the target, so it busy-wrote the FULL target at display
  rate for 37k ticks and the first accepted write after the element
  healed teleported the clip 940px. The guard (spring.ts, "Write-refusal
  guard") classifies every write three ways from a same-tick
  write+readback: MOVED (heals a latch), REFUSED (no motion on a whole
  measured grid step outside the arrival band, which re-anchors the model to the element's true position, so a
  heal can only be a bounded glide, never a teleport), and INCONCLUSIVE
  (no motion on a sub-grid landing, evidence of nothing; deliberately does
  NOT heal, so a still-wedged sliver can't silently unlatch). Five
  consecutive refusals latch the whole tick body, forced-layout reads
  included, to ~4Hz samples with a parked-style velocity decay. The
  guard covers spring writes only, deliberately: one-shot placement
  writers fail once and bounded during a wedge, and any sustained wedge
  during bottom-follow reaches the spring, the only writer that can
  busy-loop or teleport. Transitions land here plus a `frontend-errors`
  diagnostic that persists in production, rate-limited to the first
  latch per 10s window and its matching bookend (per controller). The
  trigger for the wedge itself sits below the app (renderer state;
  nothing in the codebase mutates overflow). If it recurs, this
  record's diagnostics are the root-cause capture the original incident
  lacked.
- `scroll.contentRO`: content-geometry delta, width-reflow state, and pin
  decisions (in chat the delivery is engine-sourced, not an RO fire; the
  record name stays for trace continuity, and `settleEvidence` reports
  the warm gate's per-row settle input).
- `scroll.contentRO.widthReflow`: width-only content reflow that armed
  the short layout-correction window.
- `scroll.escape.set` records the previous and current scroll owner.
- `scroll.spring.selectionPause`: one record per pause session, on the
  first spring tick that re-armed without writing because a selection
  drag crossed the element. The chase summary carries the count; this
  marks WHEN. `springActive:true` with no `spring.tick` writes and no
  such record is a different stall, not a selection.
- `chat.state` / `chat.dom`: MessageTimeline snapshots.
- `timeline.margin.diverge`: settle-flicker regression oracle. Fires when a
  row's bottom margin escapes its content box (the measured row total counts
  it; the row's content-box observer does not), which used to drive a
  `contentRO` transient and an `oscillationSnap`. Must stay silent; see
  [`settle-flicker-analysis.md`](settle-flicker-analysis.md) for the root cause
  and the `[data-row-geometry-content] { display: flow-root }` containment fix.
- `timeline.coldload`: one record per pane per thread-switch cold load
  (`utils/coldLoadTrace.ts`), consolidating the switch-to-warm timeline
  into segments instead of leaving them scattered across the
  `scroll.warmup.*` / `chat.state` records above. Fields: `source`
  (`'cache-restore'` or `'fetch'`), `fetchMs` (switch start → initial
  slice applied; `null` on a cache restore), `itemCount` (rows the pane
  holds after that slice merged, meaning what actually mounts, not the wire
  count), `settleMs` (slice applied → the warm gate's rising edge; on a
  cache restore, switch start → that edge), `totalMs` (switch start →
  warm), `warmReason` (the controller's `warmReason` at that edge:
  `'quiet'`, `'failsafe'`, `'settled'`, or `'skip'`), and `priors` (the
  size-priors replay summary stamped by MessageTimeline's warm-edge
  effect: `{source, validity, rowsResolved}` per
  `SizePriorsReplayStats` in `timelineSizePriors.svelte.ts`, or `null`
  when no timeline stamped one). A large `fetchMs` points at the
  backend/IPC leg; a large `settleMs` with `warmReason: 'failsafe'`
  points at a measurement cascade that never went quiet; `priors`
  distinguishes "no stored entry" from "entry refused (width/expansion
  mismatch)" from "replayed N rows".

  Three fields describe the gate's own cold-load behavior (see
  **Warm-Up And Restore**). `warmBeforeItems` counts warm rising edges
  that landed BEFORE the slice. On a fetch these measure the empty
  pane, so the session survives them rather than closing on one, which
  is what makes `fetchMs`/`itemCount` non-null on a real cold open.
  `warmupRearmed` reports whether applying the slice re-closed the gate;
  a fetch record with `itemCount > 0` and `warmupRearmed: false` is this
  defense regressing. `abandoned` is `null` on a normal close and names
  why otherwise: `'switched-away'` (a new switch replaced a session
  still in flight) or `'thread-changed'` (the pane's warm edge arrived
  for a different thread). Every session emits on exactly one of these
  paths, so a switch that produced no record at all is itself a signal.
  Needs a `make dev DEBUG=1` build (`VITE_AGENT_OVERFLOW_UI_TRACE=1`).

  Two more name the window sync behind the open: `paintSource` (`'l1'`,
  `'replica'` or `'none'` — which tier put rows on screen before the RPC
  answered) and `syncStatus` (the `SyncThreadWindow` verdict). A gate
  that settles before the answer lands closes the session first, so
  `syncStatus` is `null` on that record and the verdict follows as its
  own `timeline.coldload.sync` record (`paneId`, `threadId`,
  `syncStatus`, `afterCloseMs`). Read the pair together.
- `frame.loaf`: one record per long animation frame (>50ms, the spec's
  fixed threshold), session-wide (`utils/loafTrace.ts`, light-tier: the
  browser only delivers entries for frames that exceeded the
  threshold, so there is no steady-state cost). Whole-frame duration,
  `blockingMs`, rendering-phase timestamps, and top-3 script
  attribution. This covers what the chase telemetry can't: slow frames
  outside any chase, and frames whose scripts were fine but whose
  style/layout phase blew the budget (invisible to `longtask`). One
  `frame.loaf.install` record per session states whether the observer
  is live, so a capture with the install record and no `frame.loaf`
  records is positive evidence no frame exceeded 50ms. For a visible
  jump, that plus clean chase cadence points post-commit
  (WebView2/DWM presentation), not at the renderer.

Compare `scroll.contentRO` (`writeCaller`, `startSpring`,
`bumpTargetChanged` and `oscillationRecovery`) with `scroll.write`
and `scroll.follow.yield`. A pin decision can still yield to native
travel at the write. Use the native presentation check for a mismatch
between measured and displayed motion. `scrollInterleavings.test.ts`
covers ownership, movement and convergence across event orderings.

## Accepted Tradeoffs

Nested row overflow is allowed for large subagent, wait-group, and command
output bodies. Focus can jump to `<body>` when the windowing unmounts the
focused row. Syntax highlighting is backend span metadata
(`internal/highlight`); the frontend renders spans over text it already
holds.
