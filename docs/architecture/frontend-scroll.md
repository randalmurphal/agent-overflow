# Frontend Scroll Architecture

This is the durable contract for chat scrolling. It keeps the operational
rules out of `AGENTS.md` while preserving the invariants that matter when
changing `ThreadPane`, `MessageTimeline`, the timeline virtualizer, or the
scroll controller (`utils/scroll/`).

## Owners

- `MessageTimeline.svelte` owns the outer chat scroll container.
- `components/virtual/TimelineVirtualizer.svelte` + `utils/virtual/` own
  virtual row geometry. The split inside:
  - `utils/virtual/` is the bespoke windowing engine, pure data + math
    with no DOM and no Svelte: `sizes.ts` (the size store: measured px
    or estimate per row, memoized offsets), `window.ts` (visible-range
    math), `engine.ts` (the reducer: scroll/resize/measurement/length
    inputs in → mount window + totalSize + at most one compensation
    observation out), `priors.ts` (per-thread, per-row measured-size
    persistence and the estimate resolver, DOM-free; see its header for
    the per-row signature model and the storage-adapter seam),
    `priorsStorage.ts` (the localStorage-backed adapter that makes
    priors survive an app restart, not just a same-session thread
    switch), `types.ts` (the shared shapes and the `VirtualizerScrollHost`
    handshake). The adapter's two timer-driven state machines also live
    here, reading the scroller only through injected callbacks:
    `scrollEndSynthesis.ts` (synthetic `scrollend` timing) and
    `indexScrollConvergence.ts` (multi-pass `scrollToIndex`). Design doc:
    [`virtualizer-replacement-plan.md`](virtualizer-replacement-plan.md).
  - `TimelineVirtualizer.svelte` is the adapter binding the engine to the
    DOM: one lazy ResizeObserver for the scroller and every mounted row,
    scroll-event feed, spacer + absolute row positioning (`VirtualRow`),
    and the imperative handle (`TimelineVirtualizerHandle` in
    `utils/virtual/types.ts`). It is also
    the controller's **content-geometry source** in chat: the spacer
    height it writes IS the content height, so it delivers
    `ContentGeometrySample`s (`subscribeContentGeometry` →
    `stick.deliverContentGeometry`) post-flush instead of the controller
    re-observing the same element with a second ResizeObserver. Same
    observation shape, one frame earlier, no duplicate layout read on
    the streaming hot path. Each sample also carries the scroller's
    content-box viewport height. While that viewport is stable, the
    controller computes the bottom target directly as `height -
    viewportHeight` and caches that absolute target alongside the last
    observed `scrollTop`. Content deliveries and ordinary spring frames use
    those two facts without re-reading `scrollHeight` / `clientHeight` at
    display rate. Sentinel clamp detection and write-refusal retries force a
    real target read; viewport/width changes take one real resync. Composer
    clearance is scroller padding, so it cancels from `scrollHeight -
    clientHeight` and cannot become hidden target-offset state.
    Row ResizeObserver deliveries use their supplied `contentRect` directly.
    A 0×0 box is the hidden-`display:none` signal and is ignored. Do not add a
    synchronous visibility query such as `offsetParent`: it forces layout for
    every visible row while providing no information the delivery lacks.
  - **The engine never writes `scrollTop`.** Geometry changes that would
    move content above the viewport surface as `EngineCompensation`
    observations; imperative scrolls (`scrollToIndex`) compute their
    target in the engine and perform the write through the controller
    chokepoint (`scrollHost.applyScrollTarget`). There is no second
    scrollTop writer to guard against by construction.
  - **One typed scroll host.** Both virtualizers take a single required
    `scrollHost: VirtualizerScrollHost`. The type checker requires every
    member of a `ControlledVirtualizerScrollHost` (`stick.virtualizerHost`):
    `applyScrollTarget`, `onCompensation`, `knownScrollTop`,
    `liveScrollTopForMutation`, `captureShiftMark`, `readerInputRevision`
    and `trackReadingAnchor`. A standalone host
    (`standaloneScrollHost(write, overrides)`) requires only the writer;
    absent members keep the adapter defaults. Both kinds satisfy the prop,
    so `scrollContracts.static.test.ts` checks that a component creating a
    scroll controller passes `virtualizerHost` and never builds a
    standalone host.
  - **The engine's offset never trails a controller write.** Every
    chokepoint write is reported back (`onScrollTopWritten` →
    `noteScrollTopWritten`) before the scroll event carrying it fires,
    because a compensation computed between the two would be based a
    frame behind the glide and land the viewport that far back.
- `utils/scroll/` owns user scroll intent and **every** programmatic
  `scrollTop` write. Inside the package:
  - `resolver.ts` is the pure per-delivery reducer. Every contentRO
    delivery and every engine compensation observation becomes an
    observation; **the resolver's decision is the only authority on
    what, if anything, gets written**. Adding a scroll behavior means
    adding a decision branch here, not a write site somewhere else.
  - `index.svelte.ts` is the controller: the reactive flags templates
    subscribe to, geometry reads, wiring for the machines below, and
    the public API. `types.ts` holds the consumer contract; consumers
    import from `utils/scroll/index.svelte`. `reconnect.ts` owns
    reconnect catch-up recovery and `devHook.ts` the `window.__stickState`
    debug dump; the controller supplies their state through closures.
  - `ledger.ts` is the single authoritative position ledger and the sole DOM
    `.scrollTop =` / `.scrollBy(...)` write site in `utils/scroll/` (enforced
    by `scrollContracts.static.test.ts`). It tracks `knownTop` (bounded
    content coordinates separating elastic rubber-band overscroll from real
    travel), pending FIFO `scrollBy` shifts (multi-epoch commit decoding
    shared by `observe()` and `liveTopForMutation()`), monotonic `clampSeq`
    and cumulative `totalClampDelta` (`captureShiftMark()`), and cached
    post-layout metrics. Follow writes (`writeFollow`), coordinate-frame
    shifts (`writeShift`), virtualizer target placements (`writePlacement`
    with `transport: 'relative'`), and `grid.ts` calibration probes
    (`probeRelativeScrollTop`) all step via relative
    `scrollBy({ top, behavior: 'instant' })` (`writeRelativeScrollTop`) so
    calibration and runtime writes share the same DOM scroll API and compose
    with compositor scrolling-tree travel. Absolute `scrollTop = value`
    (`writeAbsoluteScrollTop`) is confined to explicit reader/restore
    placements (`forceStick`, `requestBottom`, `overlayScrollbar`) and
    resetting the private offscreen calibration scroller. Pending-epoch
    decoding and shift-clamp deduction are pure functions in `ledgerMath.ts`,
    called with an explicit snapshot of ledger state.
  - `chokepoint.ts` wraps `ledger.ts` with typed write classes
    (`writeFollow`, `writePlacement`, `writeShift`), C3 enforcement
    (follow-only writers throw in dev/test and decline in production while
    escaped, and yield without mutating DOM or ledger state when main-thread
    `scrollTop` already shows unobserved non-clamp upward travel),
    arrival-readback acceptance, and spring-tick trace sampling. Each spring
    write carries its
    same-tick bottom target; the post-write near-bottom update uses that
    target and the authoritative write readback. RO-backed scrollers still
    refresh geometry each tick, but no longer reread the same range and
    position after writing.
    It records the requested-to-readback quantization
    error but does not render a second position. Controller content must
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
    re-stick, restore-snap consent, `OverlayScrollbar` drag integration, and
    `readerScrollActive` quiet-work gating. Intent is never geometry-inferred.
    Its target-capture scroll listener reads the event-time `scrollTop` once,
    records that observation on the native event, and classifies it through
    `ledger.observe()`. The virtualizer's bubble-phase listener reuses the
    authoritative ledger/event offset instead of taking a second getter.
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
    increments. Flooring engines receive interior requests centered in their
    acceptance interval; target writes stay exact. Unexpected readbacks,
    clamping, and scale changes discard incompatible position residual.
    Retargeting preserves compatible residual and acceleration.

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
  - `observers.ts` is the content-geometry delivery pipeline and the warm-up
    (quiescence) gate. Two sources feed the one pipeline: engine-sourced
    samples in chat (`externalContentGeometry`), a contentEl ResizeObserver
    everywhere else (the activity run's nested controller). Each delivery is
    gathered here, decided by the resolver, and applied through the
    controller's chokepoint, so "a content delivery" reads in one place.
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
  - `timelineWindowAnchor.svelte.ts` owns prune-shift anchoring when the
    live window drops rows off the top.
  - `timelineRowProjection.svelte.ts` owns the node-derivation pipeline:
    structural grouping (subagent/wait/read groups), the reveal gate
    (`revealedNodes`), rail classification, and response-pill duration.
  - `timelineDiagnostics.ts` owns render/state tracing and the dev-only
    memory-stats, pane-geometry, row-resize, margin-divergence, and
    reasoning-tail-jump checks.
  - `timelineQuietWork.ts` owns the quiet scheduler: one cadence
    (structural changes + scroll end, debounced, with a recheck timer
    bridging the sentinel outliving the last scrollend) for the
    timeline's deferred structural work. Its passes: the recent-window
    prune retry, the activity-run auto-collapse releases, and the
    row-UI prune. Geometry-mutating passes run only while no glide is
    running or armed, at most one per callback. Design rationale:
    [`scroll-arbitration-plan.md`](scroll-arbitration-plan.md).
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

Do not add another owner for any of those responsibilities. In
particular, a new programmatic write path either goes through a resolver
decision and the `writeScrollTop` chokepoint, or it doesn't go in.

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

The older probe fires from two sources. The scroll callback probes on
every offset while the scroller is long enough for the top and bottom
zones to be disjoint (`autoLoadZonesDisjoint`); in a shorter window, where
an offset alone cannot say which edge the reader is heading for (a window
of collapsed runs: soak incident 2026-08-25, where any scroll event fired
`loadOlder` under a bottom-held live tail), only a decreasing offset
probes. An upward gesture (wheel up, ArrowUp/PageUp/Home, a touch drag
down the screen) probes directly through `probeOlderOnUpwardGesture`,
regardless of geometry: at scrollTop 0 no scroll event exists to carry
the probe, and the short-window case is exactly where history matters.
The newer probe keeps the geometry gate; the jump-to-latest control is its
fallback.

Both auto-load triggers share one direction-agnostic gate
(`createAutoLoadGate` in `timelineScroll.ts`). It is gesture-armed:
`disarm()` after every load that was not refused, re-armed only by a real
wheel/touchmove/keydown (the post-load `shift` compensation is a
programmatic scroll and must not re-arm) plus a 350ms cooldown fallback.
`shouldLoad` only admits. The window owns the progress guard: each edge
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
(`spliceHead`) and reports a `head-splice` compensation whose target keeps
the viewport stationary. On a pure **tail** change it does neither.
Until head-inserted rows have measured, the virtualizer also holds the
retained row that spanned the viewport top, correcting through further
`head-splice` compensations. The hold is valid only against the position
it was taken at. Scroll input ends it, and so does any authored write that
moves the viewport other than onto the compensation being delivered (a
bottom pin, a restore, a navigation, a redirected compensation, a glide of
sub-pixel frames); a later correction would otherwise pull the viewport
back from where its owner put it. The same takeover drops a compensation
still queued for the next flush, because the owner placed the viewport
against the change that compensation describes. Coverage: the "head-splice
hold and authored writes" and "scrollToIndex" describes in
`timelineVirtualizer.browser.test.ts`, and `timeline-return-pinned.spec.ts`
for the cached-thread return that pins over a fill's head splice.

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
It decides only once every mounted row has measured (the content-geometry
sample's `windowMeasured`): a load pauses auto-scroll, so a fill started
on estimates would leave a pinned reader where the estimates put the
bottom while the rows measure taller under it.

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

A deliberate change to a run's height goes through
`PaneScrollController.preserveViewportBottom` (`timelineWindowAnchor.svelte.ts`,
the same module as the prune transaction, reached via
`withViewportBottomHeld`). Today that is every activity-run collapse or
expand: the ones the reader asked for (a run toggle)
and the auto-collapse gate's batched off-screen releases. The hold is not a
call-site convention. It lives inside the registry's own mutators
(`ThreadActivityRuns.setCollapsed` /
`releaseOpenedLive`), so a new caller cannot forget it and must not wrap a
hold of its own. The one hold-free write is `expandForReveal`, reachable
only through `revealActivityRunItem`: the jump owns the viewport, and a
hold's bottom restore would write a position the jump replaces one flush
later. Holds and navigations have separate lifetimes in the restore session
(`timelineRestore.svelte.ts`): a hold never cancels a navigation, and a
navigation ends every hold when it writes. The verb can only expand, so the
hold-free path cannot be borrowed for a collapse. The releases are
not reader-requested (the gate fires precisely because the reader is
provably elsewhere), and they ride the same pause-lease transaction with
takeover `'yield'` (reader-asked toggles keep the default `'claim'`). When
the reader is holding the bottom, the yielded `requestBottom` hands off to
any armed or active spring instead of writing a bottom that already contains
a newly appended row. When the reader is NOT holding the bottom (escaped or
reading older history), an unasked `'yield'` transaction uses `'engine'`
mode: it skips tail-anchor capture and issues no absolute `scrollToIndex`,
leaving offscreen above-viewport shrinks to `TimelineVirtualizer`'s relative
engine compensation (`writeShift`). Reader-asked `'claim'` toggles still
hold the bottom edge via `captureTimelineTailAnchor` + `scrollToIndex(align: 'end')`.
One caveat follows from being unasked: the
gate runs as a 'quiet' pass of the quiet scheduler (`timelineQuietWork.ts`),
so it never fires while `autoScrollInFlight()` reports a glide running or
armed. The transaction shares the prune's shape (capture intent, pause the
spring, run the change, restore after the flush) and differs in which edge
it holds:

- **The prune holds the TOP.** Rows vanish from an edge nobody is looking at,
  so the first visible row keeps its offset and the change is absorbed below.
- **A toggle holds the BOTTOM** (`captureTimelineTailAnchor`, restored with
  `scrollToIndex(align: 'end')`). The change is absorbed ABOVE the viewport:
  an expanded run reveals itself over the rows the reader is already reading
  instead of shoving them down the page, and collapsing gives the height back
  the same way. Holding a row above the change is what makes a toggle "open
  downward", which is the wrong direction for something they clicked.

The `pauseAutoScroll` half is not incidental. Without it an expand while
bottom-pinned reaches the controller as content growth and springs across the
whole delta, which for a collapse-all is most of the conversation, animated. Under the
transaction the sticky branch instantly re-pins the new bottom, so there is
nothing left to animate.

Both restores rely on `scrollToIndex` converging: the target is recomputed as
measurements land, so one `tick()` is enough to schedule a restore whose rows
have not been measured yet. The navigation holds its destination by row KEY
and re-resolves the index on every pass: the data can change inside its
settle window (the viewport fill's load-older prepending a page, a subtree
hydrating), and an absolute index would re-fire onto whichever row then sat at
it, a page above the target (the rail's "latest" jump landing rows early,
bug-report-20260918T143935Z; regression: the prepend-mid-convergence test in
`timelineVirtualizer.browser.test.ts`). A destination the data dropped ends
the navigation. Each pass renews a settle window of 150ms followed by two
rendered frames: the measurement a pass's write causes lands in the first
frame rendered after it, and a main thread too busy to render for 150ms
otherwise ended the navigation before that measurement moved its destination
(regression: the settle-floor test in `timelineVirtualizer.browser.test.ts`).
The pending navigation outlives the transaction by these windows, so it
carries a takeover guard: a pass only
continues while the viewport still sits where the navigation's own writes (and
compensations delivered on its behalf, and the browser's clamp when the
content under it shrinks) left it. Each pass reads where its write landed
back from the scroller and clamps expectations to the scroller's range, not
the engine's: content after the rows (chat's "Load newer messages" footer)
keeps a position the engine would call out of range. A write the browser
clamped short, because the DOM did not hold the rows the engine planned yet,
is written again on the next pass (regression: the "browser scroll range"
tests in `timelineVirtualizer.browser.test.ts`). Anything else moving the viewport (a
reader gesture, the spring's next glide) cancels it, because a stale
absolute target re-fired over new motion is a visible yank (the
release-then-glide "snaps mid-animation" bug; regression:
`timelineVirtualizer.browser.test.ts` takeover tests,
`activityRunAutoCollapse.browser.test.ts` glide-yank test). The takeover
guard cannot see growth the navigation itself keeps chasing, so align-end
convergence also excludes the DESTINATION row's own growth: once a pass has
written against a measured destination, size gained past that baseline is
subtracted from later targets. An align-end target decomposes as
offset + size − viewport, and only the offset half (a fold's RO landing
above, an estimate correcting) is the navigation's to hold. The size half
growing is live content; chasing it re-fired the navigation as instant
writes when streaming resumed inside the settle window of an auto-collapse
bottom restore (bug-report-20260731T211929Z; regression:
`appendAfterQuiet.browser.test.ts`, the settle-window test).

The same holds for a target past the end of the rows, at any alignment. The
engine clamps it to that end, so it moves when the rows from the destination
on grow. While one of those rows is an estimate, that movement is the
correction the passes exist for. Once all are measured it is live content (a
log's next line, a row appended): the first pass that finds the clamped
target over a fully measured tail records the height from the destination's
top to the end, and growth past it is kept out of the clamp. A view that
landed at the end of a short list stays there until its owner moves it
(regression: the "list's end stopped short" tests in
`timelineVirtualizer.browser.test.ts`, the grown-log test in
`reviewCILogFind.browser.test.ts`).

**Bounded by the scrollback that exists.** Opening upward spends `scrollTop`,
and a run near the top of a thread may not have enough. The write clamps at 0
and the remainder falls downward. Inherent (nothing scrolls above the first
row), not a fallback path.

## Warm-Up And Restore

A fresh timeline mount places unmeasured rows at estimated heights and
corrects them as the per-row ResizeObserver fires. On long threads that
correction can shift the viewport by hundreds of pixels, so chat hides
`contentEl` while `!stick.isWarm`.

Warm-up stays closed until a content ResizeObserver event has fired and
then gone quiet for `QUIET_MS`, or until `FAILSAFE_MS` elapses. The quiet
timer is gated on ResizeObserver evidence; do not replace it with a plain
wall-clock delay.

A consumer that knows its async typesetting (the markdown renderer's
katex/mermaid) has settled can pass `quietContextSignal` to shorten
the quiet window to `SETTLED_QUIET_MS` (~one frame). That shortcut is
itself gated on **geometry stability**: `quietContextSignal` is blind to
the engine's estimate→measure cascade, which grows `scrollHeight` over a
series of contentRO fires spaced wider than `SETTLED_QUIET_MS`. Revealing
on the short window mid-cascade shows the surface land right, flicker as
the cascade finishes, then land right again. That is the idle-thread
flicker. So
the controller only takes the short window when the latest contentRO
height delta is `≤ WARMUP_SETTLE_EPSILON_PX`; a larger delta (or the
first fire, which has no baseline) holds the conservative `QUIET_MS`
window, which each cascade fire resets so it closes only once the cascade
goes quiet. A height delta of exactly `0` (a width-only / padding-var
reflow) carries no new height information, so the gate keeps the prior
magnitude rather than reading it as "settled". Otherwise a reflow firing
in the gap between two cascade steps would trip the short window early
(the cold-boot residual, where steps are far apart and font/layout
reflows fire in the gaps). Reveal tracks `scrollHeight` stability, never a
guess at how long the cascade takes. This lengthens the hidden window for
genuinely cascading threads (the ones that would have flickered) by the
minimum needed; `FAILSAFE_MS` still caps the worst case.

The signal MessageTimeline supplies is composed:
`anyMarkdownSettledSinceArm || mountedMarkdownCount === 0`. The second
term is **settled-by-absence**: a mounted window containing zero
`ChatMarkdown` rows (all tool output / terminals / images) has no async
typesetting coming, so it must not sit behind the conservative window
until the failsafe. Presence is a live count registered through
`CHAT_MARKDOWN_PRESENCE_CONTEXT`, which makes the signal *withdrawable*:
a markdown row mounting after the quiet timer armed flips the signal
back to falsy, and `notifyQuietContextSignalChanged` then DISARMS the
armed timer. The settled-by-absence license is gone, and only an earned
settle (or the failsafe) may open the gate.

The geometry gate only ever masks the cascade. It cannot prevent it,
because the cascade settles in bursts spaced wider than any safe quiet
window (trace `bug-report-20260622T225817Z`: a final +200–500px burst
landed ~160ms after reveal, longer than even `QUIET_MS`). For a
**revisited** thread the cascade is instead *eliminated*: the engine's
row estimate resolves each unmeasured row from the previous visit's
persisted measurement (the priors replay, described in "Row And Payload
State" below), so the surface mounts at its final height. Chat's
engine-sourced geometry samples carry the per-row settle evidence that
proves it (every mounted row measured, all within
`WARMUP_SETTLE_EPSILON_PX` of their estimates), and the warm gate then
reveals **immediately**
(`markWarm('settled')`), skipping the quiet wait entirely, once the
markdown-settled signal also confirms no late typesetting wave is
coming. A cold mount's corrections are tens-to-hundreds of px, so it can
never fast-path; late async growth (mermaid, images) lands as a
correction and holds the gate exactly as before. Priors are per-row and
persist past a restart (`utils/virtual/priorsStorage.ts`), so the
"revisited" case above now also covers a thread reopened after a fresh
app boot, not just a same-session thread switch. The boot window only
needs to be a suffix of a previously-captured, possibly much larger,
window (see priors.ts's header for why the per-row key makes that
robust to window-composition changes). The geometry gate therefore
guards only a **genuine first-ever** visit to a thread, or rows whose
content changed since their last capture (a per-row signature miss).
Those are the cases where no valid prior exists and the estimate→measure
cascade is unavoidable, and the gate is best-effort there. Both defenses coexist: priors
remove the cascade when they can, the gate hides it when they can't.

On thread switch, `MessageTimeline` must call `stick.armWarmup()` from
`$effect.pre` so `isWarm=false` before the new DOM paints. The restore
effect then calls `stick.forceStick({ reason: 'restore' })` and schedules
one rAF `observe('content')` settle pass for late composer padding, row
measurement, or Streamdown layout changes. The rAF pass is escape-aware.

**That arm does not survive a fetch.** On the cache-miss path the pane
sits EMPTY for the whole `ListThreadSliceAround` round trip, and an empty
mount window is still a content-geometry delivery. The virtualizer
reports `totalSize` 0, which arms the quiet timer exactly as a real
cascade fire would, and the gate opens ~`QUIET_MS` in, against nothing.
(The gate's own "arm the quiet timer only on geometry evidence" rule
covers *no source yet*, not *no content yet*; under the RO-backed source
the two coincided, because an unmounted `contentEl` has no observer.) So
the rows that arrive 100–300ms later would mount through an open gate and
run their estimate cascade in front of the reader.

The **initial-slice re-arm** closes it again: `applyInitialSlice`'s call
site in `threadPaneScroll.svelte.ts` (`armInitialSliceWarmup`) calls
`PaneScrollController.armWarmup` synchronously with the item mutation
(strictly before the flush that mounts those rows, the same ordering
contract `markStructuralContentPending` carries), so the hide covers the
mount from its first paint to the quiet edge, and `FAILSAFE_MS` still
bounds it. Scope is exact, and each exclusion is a blank flash avoided
rather than a missing case:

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

The chat adapter maps it to `armWarmupWithReset`, not the bare controller
call: the incoming rows' markdown has not typeset yet, so the
settled-since-arm latch has to start the cycle false or the shortened
quiet window would open on a stale settle.

Same-thread reloads must watch `pane.switchGeneration`, not just
`pane.threadId`, because revert/reload can replace items without changing
the thread id.

The controller also exposes `warmReason` alongside `isWarm`: which of
`'quiet'` / `'failsafe'` / `'settled'` / `'skip'` last opened the gate, or
`null` before it has opened for the current cycle. It is reporting-only
(see "Cold-load trace" under Diagnostics); no consumer should branch
scroll behavior on it.

## Intent And Programmatic Writes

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

Down input (wheel, key, touch) is the only consent path for re-sticking
after escape, and it re-sticks on arrival, not proximity
(`restickFromUserInput` traces the `ArrivalProof` that justified it). Two
distinct quantities track a live down gesture: requested travel
(`downGestureRequestedPx`, never spent; for touch, the finger's drag
distance) sets how close it must land, while the landing budget
(`downLandingTravelPx`, spent as scroll events land) bounds how far a late
scroll may move after the 250 ms window. A gesture whose requested travel
exceeds `AUTO_FOLLOW_BOTTOM_EPSILON_PX` may land within that tolerance
(rounding, OS acceleration, a bottom that moved); a smaller one must reach
the bottom clamp (`bottomClampTolerancePx`: `LEDGER_CLAMP_TOLERANCE_PX` plus
the engine's readback epsilon), so a reader who scrolled a few pixels up is
not pulled back by a trackpad rebound. The tolerance is fixed when the scroll
event arrives, before the landing spends the gesture's landing budget. A native
scrollbar drag records no travel; dragging the thumb to the end is the
request, so it keeps the full tolerance. A down input while the scroller
already sits at the clamp re-sticks at once (because it produces no scroll
event), except when an upward input from the clamp has uncommitted upward
travel not yet offset or settled by a scroll event, preventing a same-frame
trackpad micro-rebound from undoing escape before the compositor commits. A
down gesture made while escaped stays pending until its scroll lands, with no
clock. A gesture with a known scroll distance carries that distance as its
landing budget, because a smooth scroll lands over several events: a wheel its `deltaY` in
pixels (line and page modes converted by `wheelDeltaPx`; a second wheel
adds to it), PageDown or Space the scroller's `clientHeight`, End no limit.
Each unambiguous non-authored scroll event spends what it moved (under a pixel
left counts as spent: a fractional delta's rounding); one that lands at the
bottom (within the gesture's landing tolerance) while travel remains re-sticks
synchronously however late a loaded host delivers it. Spending the travel, an
upward event, a native clamp, or an event that moves further than the travel
left plus the epsilon ends the late-landing gesture, so a later scroll with no
input of its own (find-in-page, focus, an anchor) after the 250 ms recent
down-intent window expires does not re-stick (inside the live 250 ms window,
downward motion reaching the true bottom still re-sticks by design to
accommodate OS/browser scroll acceleration; see
[`scroll-contracts.md`](scroll-contracts.md) C5). Coordinate-frame
shifts (`kind === 'shift'`) are authored by `ledger.ts`: they spend nothing,
translate `downIntentShownEnd` by the shift delta, and never trigger a landing.
Absolute placements (`kind === 'place'`) clear `downIntentShownEnd` and end an
End. An arrow key or touch fling has no known scroll distance, so its landing
budget is unbounded on its first unambiguous scroll event (for touch, the
finger's drag distance still sets `downGestureRequestedPx`). An upward escape, a re-stick, or a
detach also ends the pending gesture. Motion that continues a gesture past its
first scroll event re-sticks through the 250 ms recent down-intent window,
which each further downward user scroll renews. Scroll classification in
`intent.ts` is strictly synchronous on the `scroll` event (no deferred timer
and no resize-correlation window). `attach` is untracked: consumers attach from
an effect whose teardown detaches, and a subscription to the controller's
near-bottom state would re-run that effect at the bottom and drop the pending
gesture.

A down input also records the bottom target it aims at
(`downIntentShownEnd`). The browser clamps a gesture to the end that stood
when it computed the gesture, so a wheel or an End key's smooth scroll lands
on that end even when rows mounting at the tail measure taller and move the
bottom first. Landing on it, within the gesture's landing tolerance and by
the reader's own movement, re-sticks, and the view then follows to the
moved bottom through the pinned-growth path (`notifyLiveContentMaybeGrew`).
The aimed end lives as long as the recent window or a pending landing does,
so a gesture's late landing on it re-sticks too. Authored coordinate-frame shifts translate
`downIntentShownEnd` rather than arriving on it; a later input re-aims; a
position past the aimed end is not arrival.

A selection drag pauses the spring in place and escapes on the scroll
events it causes (`isSelectingInside`: the primary button is held AND the
selection's range shares ancestry with the scroller; a collapsed caret
counts, matching the upstream port). The button half is READ from
`event.buttons` on the pointer stream, never latched from a
mousedown/mouseup pair: a native drag-and-drop (pane title handle,
sidebar row, browser tab) fires mousedown and then no mouseup or click,
and the latched version stayed "held" until the next click, so every
spring in the app re-armed without writing while `isAtBottom` stayed true
and no jump button appeared (bug-report-20260903T221457Z). `dragstart`
and window `blur` clear it synchronously; `pointermove` resyncs. Touch is
excluded (a finger is a scroll or a tap). The real-browser proof that a
drag swallows the release lives in
`scroll/selectionTracking.browser.test.ts`.
A `dragstart` inside the scroller from anything but an explicit
`draggable="true"` element is canceled (`handleDragStart`): pressing on
already-selected timeline text and moving would otherwise start a native
drag session the app has no drop target for, and the browser process owns
that session once it begins. The veto keeps the button state held, read
from the event's own bitmask, since the pointer stays with the page.
Paused frames still advance the spring's clock without advancing its motion.
Releasing selection must not integrate the pause or classify it as a browser
stall (`spring.test.ts`). Escape remains a synchronous controller fact;
reactive consumers subscribe through its revision. Svelte teardown can read
previous rune values, so persisting an escape from a reactive boolean alone
loses same-batch input (`intentSnapshot.svelte.test.ts`).

Programmatic scrolls go through the controller:

- `forceStick({ reason: 'user' })` for explicit bottom-follow.
- `armRestoreSnap()` (sets the defensive escape, then arms consent)
  followed by `forceStick({ reason: 'restore' })` for thread
  restore. While the consent is armed, `restorePending` reports true;
  `isAtBottom` keeps its honest meaning. The chip predicate is
  `!restorePending && !isAtBottom` (chat also ors in `hasMoreNewer`),
  so the chip stays down until the restore lands or a gesture clears the
  consent: the escape in that window is the controller's guard, not
  reader intent. Every bail path out of a restore transaction must
  consume the consent, through the restore itself or
  `clearRestoreConsent()`.
- `markAtBottom()` for empty-timeline restore without writing scrollTop.
- `markEscaped()` for reader-asked navigation away from the bottom (a
  jump to an item, the anchor restore of a position the reader left).
  Loads, fills and restores never write intent: a prepend under a
  following reader leaves them following, and an escape asserted there
  is saved into the thread snapshot and replayed on every later visit.
- `requestBottom({ takeover })` for every out-of-band "put the reader at
  the bottom" placement: transaction restores
  (`timelineWindowAnchor.svelte.ts`), the pause-release re-pin, and the
  host-layout re-pin. The takeover is the arbitration rule that replaced
  those callers' pairwise stand-down guards: `'claim'` (the reader asked,
  as in a disclosure click) cancels any bottom-follow program and places
  instantly, because user intent always may retarget the viewport;
  `'yield'` (the system asked) hands the trip to an engaged program (a
  glide running or a structural-append arm holding one ready, exactly
  `autoScrollInFlight()`) and writes nothing, because a one-shot
  absolute write landing mid-glide collapses an animation the reader is
  watching into a snap. The escape rule lives inside the API, not in
  caller discipline: a `'yield'` while `escapedFromLock` writes nothing
  at all, and a `'claim'` ends the escape (user intent re-establishing
  bottom follow, with `markAtBottom`'s intent-state sweep.
  `forceStick` routes its own cancel-and-place through this same claim
  path). Virtualized surfaces pass a `write` callback
  (`scrollToIndex(last, {align:'end'})` + `markAtBottom()`) so
  placement converges through the engine; beyond escape,
  `requestBottom` presumes bottom intent, so callers gate on their own
  "was the reader holding the bottom" predicate first.
- `observe(kind)` for out-of-content geometry changes ('content',
  'live-content', 'composer-geometry', 'host-layout').
- `pauseAutoScroll()` for drag/resize leases.

The virtualizer's own imperative scrolls route through the same
chokepoint: `listRef.scrollToIndex(...)` computes the target in the
engine and performs the write via the controller's `applyScrollTarget`
(reached through `scrollHost={stick.virtualizerHost}`), so index scrolls are tagged
and attributed like every other controller write, with no wrapper call at
the call site. Engine compensation observations arrive through
`applyEngineCompensation` (see **Engine Compensation Routing**).

Every programmatic scroll write flows through `chokepoint.ts` into the single
position ledger (`utils/scroll/ledger.ts`), which owns:

- `knownTop`: bounded content-coordinate position (`[0, maxScroll]`), keeping
  macOS elastic rubber-band overscroll (`< 0` or `> maxScroll`) out of content
  coordinates so bounce return never triggers a false clamp or reader move.
- Pending FIFO `scrollBy` shifts (`unackedShifts`, O(1) bounded): coordinate
  shifts (`writeShift`) use `scrollBy({ top, behavior: 'instant' })` so macOS
  WKWebView preserves native ScrollingTree momentum during above-viewport
  compensations. Autonomous follow writes (`writeFollow`) and virtualizer
  target placements (`writePlacement` with `transport: 'relative'`) also step
  via relative `scrollBy({ top, behavior: 'instant' })`
  (`writeRelativeScrollTop`) from the raw `scrollTop` readback, while keeping
  the same ledger commit semantics as absolute `writePlacement` (clearing
  pending shifts so subsequent reader travel stays unambiguous and identical
  to absolute writes on synchronous surfaces). `writeFollow` still checks live
  `scrollTop` through the ledger classifier first and refuses without mutating
  DOM or ledger state if unobserved non-clamp upward travel is already visible
  on the main thread. Explicit reader/restore placements (`forceStick`,
  `requestBottom`, `overlayScrollbar`) remain on absolute `scrollTop = value`,
  selected at runtime from `SCROLL_WRITE_CALLER_META[caller].transport`. A
  single non-mutating `resolvePendingEpoch` decoder is shared by `observe()`
  and `liveTopForMutation()`, handling pre-commit drain events, partial prefix
  commits (with or without coalesced motion), and full commits consistently.
- Monotonic `clampSeq`, cumulative `totalClampDelta`, and `knownTopSeq`:
  `clampSeq` increments whenever the live DOM range shrinks beneath `knownTop`
  (`knownTop > maxScroll + 1` at the new `maxScroll`), so sentinel oscillation
  recovery checks `clampSeq !== entrySeq`. `captureShiftMark()` returns an
  opaque `ScrollShiftMark` (`{ clampDelta, knownTopSeq }`) that scopes negative
  `writeShift` browser-clamp deductions to clamps witnessed strictly after that
  compensation was queued and ensures a stale pre-scroll `knownTop` never
  overrides a fresh `preTop` captured before the shrink.
- External bottom target rounding: `Math.round(height) - Math.round(viewportHeight)`
  matches CSSOM integer `scrollHeight - clientHeight` during read-free
  streaming frames, and `spring.ts` verifies once against live DOM
  (`targetScrollTop(true)`) at sentinel entry and final arrival so fractional
  layouts never strand a 1px bottom gap on floor-on-write engines (WebKit).

Architectural guardrails:

- Enforced statically by `scrollContracts.static.test.ts`: keep a single
  `.scrollTop =` site in `utils/scroll/` (`writeAbsoluteScrollTop` in
  `ledger.ts`), ban `.scrollTop +=` and `.scrollBy(...)` outside `ledger.ts`
  in `utils/scroll/` or inside `TimelineVirtualizer` / `LongListVirtualizer`,
  keep `writeFollow` on literal `'relative'` transport, read
  `SCROLL_WRITE_CALLER_META[caller].transport` in `chokepoint.ts`, and
  restrict `transport: 'absolute'` to `forceStick`, `requestBottom`, and
  `overlayScrollbar`; register every scrollable
  transcript container under `components/chat/` with `use:nestedScroll`;
  clear a reader's escape only in intent's `restickFromUserInput` (called
  only from its three arrival proofs) and the controller's `markAtBottom`;
  keep the landing band out of the immediate re-stick; schedule no timer,
  microtask or frame callback in `handleScroll` itself.
- Enforced by types and runtime in `chokepoint.ts`: follow-only callers route
  only through `writeFollow`, which throws in dev/test and declines in
  production while `escapedFromLock` is true (C3) and refuses to overwrite
  unobserved main-thread non-clamp upward travel.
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

The engine compensates for geometry changes that move content above the
viewport: above-viewport row remeasures (`remeasure-above`) and load-page
head splices (`head-splice`). It does so by **reporting** an absolute
scroll target instead of writing `scrollTop` itself. `TimelineVirtualizer` forwards each
`EngineCompensation` to the controller's `applyEngineCompensation`, which
delegates the decision to the pure `resolveEngineCompensation`
(`utils/scroll/resolver.ts`) and applies at most one write through the
controller's chokepoint. The controller is the single `scrollTop` writer
during follow by construction (browser clamps are native and untagged).

Delivery timing is load-bearing: the virtualizer queues the compensation
and delivers it from a post-flush `$effect` (after the spacer height and
row offsets reflect the new geometry, still before paint), so the
resolver samples live `scrollHeight`, and a target beyond the old maximum
cannot clamp. The rationale lives in `TimelineVirtualizer.svelte`
("Post-flush write timing"); the regression test is the "write timing"
describe in `timelineVirtualizer.browser.test.ts`.

### The row that spans the viewport top

Rows entirely above the top compensate by their exact size delta; rows at
or below it need nothing. The at-most-one row **straddling** the top is
neither: growth in its off-screen-above part shifts everything visible
down, growth below the top is ordinary reflow, and whole-row
`[index, height]` cannot say which happened. It historically compensated
nothing, leaving up to one row's worth of uncompensated shift whenever a
tall row's off-screen head grew (late KaTeX/mermaid, a decoding image, a
width reflow re-wrapping the window).

`utils/virtual/readingAnchor.ts` supplies the missing split by hit-testing
the element painted at the viewport top and recording its offset **from
the top of its own row**. Row-relative is the whole trick: rows are
absolutely positioned at engine offsets, so a row's own position is a pure
function of the above-rows arithmetic that is already exact. Anything that
moves the anchor *within* its row is intra-row growth above the reading
position and nothing else, so the two corrections compose without any
chance of double-counting.

The engine stays DOM-free: `applyMeasurements` takes an optional measurer
and calls it only for the straddling row, only when that row's height
actually moved. `boundStraddleShift` then clamps the answer to the row's
own delta (same sign, no greater magnitude), a physical bound, since the
part above the reading position is a *part* of the whole. That is what
keeps the DOM measurement non-load-bearing: a stale anchor, a re-rendered
subtree, or a NaN can only pull the correction back toward zero (toward
the historical behavior), never past it into an over-correction.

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

Tracking is gated on `scrollHost.trackReadingAnchor`, which the
controller's `virtualizerHost` answers as "the controller does *not* hold
bottom-follow intent". While pinned, the
per-beat pin write already absorbs growth anywhere in the content, so the
correction is unnecessary and a hit-test per scroll event would be pure
cost. The gate is re-read when the measurer is *called*, not only when the
anchor is sampled: bottom-follow can be regained with no scroll event and
no measurement pass (`markAtBottom`, `forceStick`, the resolver's own
`setIsAtBottom`), and a stale armed anchor would otherwise land a sub-row
correction on top of the pin write. Coverage: the "straddling-row
attribution" describe in `timelineVirtualizer.browser.test.ts` (real
layout, including that transition), `readingAnchor.test.ts` for the
measurement, and `engine.test.ts` for the attribution and its bound.

The resolver's decision order (each tier's regression provenance is
documented at the function):

- **head-splice pass** applies head mutations (load-older prepend, paged
  head-drop prune, a tail-following run clip's window advance)
  verbatim: the engine's offset math is exact and the anchor must hold.
  A head splice displaces `scrollTop` while the content height, and so
  the bottom target, stays unchanged, which is byte-for-byte the shape of a
  browser clamp after a content dip-and-restore; the provenance ledger
  is what keeps the sentinel's oscillation guards from snapping the
  splice's stated growth in instead of gliding it
  (bug-report-20260801T213259Z, think → bash inside a run clip). The
  splice's write goes through the chokepoint, so the ledger explains
  the displaced position and the guards find no clamp evidence. No
  special-casing at this tier.
- **reading pass** (not warm, not at bottom, escaped, or paused): the
  compensation lands unchanged (mount cascades, mid-thread reading).
  Above-viewport visual stability is the whole point; suppressing these
  visibly shifts the reading anchor.
- **anchor-redirect** applies when the compensation requests a target
  meaningfully *above* the bottom target while intent is pinned and
  either (a) the DOM is already at true bottom (within
  `AUTO_FOLLOW_BOTTOM_EPSILON_PX`) or (b) no spring chase is in flight
  (`!springActive`, the idle displaced case): the write is rewritten to
  `targetScrollTop()`. The engine's `delta` only compensates
  above-viewport remeasures, not the at/below-fold growth that pushed
  the bottom down, so letting the requested value land paints short of
  bottom. That is the cold thread-switch flicker for (a); for (b), a post-warm
  remeasure burst that grows the total in the same delivery defeats the
  pinned-DOM check and strands the viewport viewports above the bottom,
  displacement the next growth's spring then pays off as a multi-second
  visible glide (bug-report-20260822T020840Z, seq 64892: an idle
  reopen's `remeasure-above` left an 8118px gap). Only an in-flight
  chase keeps verbatim relocation, because the spring re-reads
  `el.scrollTop` per tick, so relocating it is loss-free.
  A redirect that actually moved the viewport (landed more than the
  epsilon from where it was) also opens the observers' 250ms
  **pinned-remeasure settle window**: contentRO deltas inside it carry
  `pinnedRemeasureActive` and sync-pin instead of gliding, because they
  are the same correction wave still landing, not the bottom advancing.
  The window is fixed, deliberately not refreshed by the deltas it
  classifies, so a streaming turn that starts inside it cannot be
  converted into indefinite sync-pins.
  The **cold-load settle window** covers late initial measurement and
  typesetting: warm-up arms open it, and post-warm growth sync-pins while
  it remains open. The first delivery with live transcript content or an
  armed structural append retires it; it also expires after 8s.
  `skipWarmup` clears it.

  History reconciliation has an explicit lifetime independent of those
  windows. `installTimelineItems` advances `historyRevision`, shared by
  the main and scoped agent timelines. Before rendering that revision,
  `timelineReconciliation` acquires a controller correction lease. It
  releases the lease after the virtualizer has freshly measured its
  mounted rows and committed their geometry. Retained rows are measured
  even when their size is unchanged; rows entering the window join the
  measurement barrier. Replacement and unmount cancel obsolete requests.
  Live activity cannot retire this lease. The normal escape and pause
  rules still apply, so reconciliation cannot reclaim a reader's scroll
  position or override reconnect recovery.

  These correction sources feed `pinnedRemeasureActive`. The trace
  distinguishes `coldLoadSettleActive` and `contentReconciliationActive`.
- **pass**: anything else applies verbatim, mid-chase included. The
  compensation is an exact coordinate shift: layout moved the content
  under the viewport by `delta`, and the write moves the viewport by the
  same `delta` before paint, holding the visual field stationary. The
  spring re-reads `el.scrollTop` every tick, so an applied write
  mid-chase just relocates the chase. The remaining gap is unchanged
  and the glide continues.

There is deliberately no **mid-chase decline** tier. The virtua-era gate
declined sub-viewport compensations while a spring chase was in flight,
but declining an exact compensation is what *caused* the visible jump: a
background completion patching its collapsed tool row above the viewport
shifted the content under a stationary viewport by the row's height
delta, then the spring re-chased the same distance (2026-07-21). Nor is
there an animation tier: the resolver's engaged tiers key on observed
geometry (`pinned` + `moves-away`), which makes spring-lifecycle timing
irrelevant to compensation handling. That is what retired the cross-file
invariant that the animation-mode hold outlast
`RETAIN_ANIMATION_DURATION_MS` (and, later, the mode latch itself).

Routed writes are controller writes: attributed (`engine.compensation` /
`engine.anchorRedirect` in the `scroll.write` trace) and self-tagged for
the scroll handler like every other programmatic write. Decision-level
coverage lives in `resolver.test.ts`; the controller wiring in
`scroll/index.svelte.test.ts` ("engine compensation applier"); the
adapter seam (delivery timing, windowing, measurement) in
`timelineVirtualizer.browser.test.ts`; and the user-visible outcomes in
`compensationOutcome.browser.test.ts`.

## Live Content Animation

Autonomous content growth while pinned at the bottom has **one**
behavior: the chase glides. There is no per-delivery animation mode and
no "was this real content?" classifier in the physics path. The resolver
asks only whether springing is *allowed* right now
(`springGateIsOpen({springStopRequested, paused, isAtBottom, escaped,
prefersReducedMotion})`), every input being an explicit signal about
scroll state or user preference, never a guess about what produced the
pixels.

This is deliberate. The controller cannot distinguish "content arrived"
from "layout got corrected": a shiki highlight resolving, KaTeX
typesetting, a mermaid diagram sizing, an image decoding, and a text
chunk landing all reach it as the same thing: the content box got
taller under a pinned viewport. The retired `animationMode` latch
guessed, keyed on a 500ms window after the last *stamped* content
advance, and every growth that landed outside a stamp window teleported
instead of gliding. Both of the 2026-07-25 jank reports were that one
bug: a background command completing while the agent was idle (nothing
stamps, the row jumps in), and post-turn markdown/highlight drain
(stamps lapse mid-settle, so the tail alternates glide and jump).
Misclassification is now impossible because there is no classification;
both routes end at the same scrollTop, so the worst case degrades from a
teleport to a slightly unnecessary glide.

`prefers-reduced-motion` (OS setting or the app's low-power toggle) is
the one input that turns growth back into an instant pin, which is the
correct semantic for it.

### Motion that is not a scroll write

A row promotion (a narration block leaving its activity run, see
[activity-runs.md](activity-runs.md#a-narration-block-leaves-the-run-on-the-spring))
changes two box heights per frame. It steps them with `SpringValue`, which
shares `SpringVelocity` with `SpringMotion`, so the boxes and the follow that
chases them move on one velocity law. The controller sees ordinary content
growth and needs no promotion-specific input.

### Liveness is a separate question

`lastLiveContentAt` still exists, and `ThreadPane` still stamps it
whenever live timeline content advances: assistant prose, thinking,
compaction reasoning, direct text patches, visible-field updates to
already mounted rows (a running tool row growing its output preview per
flush window, or running→completed result chrome landing), and wire
appends / reveal-gate releases entering the loaded tail (via
`armLiveContentAppendSpring`, below). `MessageTimeline` turns it into a boolean with `isLiveContentActive(now, lastLiveContentAt,
LIVE_CONTENT_ACTIVE_HOLD_MS)` and pass it as the controller's
`liveContentActive` option. Stamps are scoped to the row's transcript;
agent children and nested completion siblings do not mark the main
transcript live. Each mounted agent scope subscribes for its own lifetime.
Unchanged summary patches do not stamp activity.

It answers a different question: **is more content expected imminently?**
The live signal retires the initial cold-load settle window. It also serves
two ongoing motion consumers:

1. **The spring sentinel** (`spring.ts`). When a chase arrives and no
   target change has landed within `RETAIN_ANIMATION_DURATION_MS`, an
   active liveness reading keeps the sentinel alive across the gap
   instead of cancelling. That is what holds `springActive` true for
   the springActive-keyed resolver carve-outs (negative-delta,
   overshoot, idle deadband) through an inter-chunk pause. Without the
   distinction the sentinel would be immortal: a permanent 60Hz rAF per
   pane, since growth alone would always want a spring.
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

Getting liveness wrong is cheap by construction: the worst outcome is a
sentinel restart or one extra rAF, never a teleport. The 500ms hold is
pure tuning, and unlike the latch it replaced it is not load-bearing for
motion quality.

Structural transcript appends additionally have a one-shot:
`markStructuralContentPending()` marks the next near-term command/tool
row growth as append-driven even when nothing stamped liveness. When a
chase starts from the one-shot alone, it cancels on arrival instead of
entering the streaming sentinel, so later negative geometry corrections
sync-pin invisibly instead of deferring to a dead chase after the append
settles.

The pane data layer is the sole owner of the arm, with two arm shapes in
`threadPaneScroll.svelte.ts`: `armLiveContentAppendSpring` (arm + liveness stamp)
for `applyProviderItemUpserts` (a wire append to the loaded tail),
`recomputeRevealPass` (the reveal gate releasing withheld rows, which are
already in `pane.items` and mount without any upsert in that flush) and
`syncRenderedFlushRows` (a queued message's held quiet row confirmed and
moved past the loaded tail: the hand-off from the send-queue preview to the
timeline is that message appearing, and the row is rewritten in place, so
the wire-upsert arm never sees an append), and bare
`armStructuralSpring` (arm only, no stamp) for the replacement row of an
edit-and-resend. A sent message appears through the wire-append arm when
its row arrives. All arm sites run
synchronously with the data change, strictly before the Svelte flush in
which the virtualizer measures the new/released rows and delivers their
geometry sample. An effect-based arm (MessageTimeline's former
live-follow signature effect) loses that ordering race, so the append's
own growth is seen a frame late by the sentinel and the viewport path;
a turn-keyed effect is additionally blind to appends landing after turn
end (interrupt echo, force-closed tool rows), which under the retired
mode latch sync-pinned as whole-viewport teleports
(bug-report-20260702T193212Z). The arm is a TTL refresh
(250ms), so double-arming (an upsert whose recompute also releases rows)
is harmless. Each arm also schedules a one-frame-after-flush
`observe('live-content')` nudge, so growth that never fires a
content-geometry delta (a thinking row tail-pins its clipped body
internally while the next top-level row mounts) still gets a bottom
re-check. A burst shares one pending flush and one owned frame/timeout
pair, with both handles cancelled on replacement, opt-out, or detach. A
monotonic token rejects already-dispatched stale callbacks and a
`switchGeneration` capture cancels stale ones across switch/reload/clear.

Restore safety is layered: `armStructuralSpring` itself gates on
`pane.loading` (the whole switch+load settle is a restore, not an
in-turn append, per bug-report-20260622T041049Z), the reveal arm
additionally requires that the boundary change actually releases rows
that still exist (`boundaryChangeReleasesRows`: a gate dropping because
the lone streaming row drained, or because a revert removed the tail,
mounts nothing) and never fires across a switch because
`disposeAllSmoothers` nulls the boundary first, and the controller's
warm gate independently pins the post-restore settle.

`spring` is an eligibility signal, not an unconditional animation. If
`contentRO` observes a content-width change, the controller opens a short
width-reflow settle window and sync-pins paired height corrections. This
keeps pane, sidebar, and window reflows (including Mermaid `useMaxWidth`
height changes in the rendered window) from producing a visible
half-viewport spring chase just because live content advanced recently.
During that window, the compensation resolver passes the engine's
anchor-preserving writes for the same reason.

Negative content deltas usually sync-pin when the user intends to stick,
but a small negative correction during an active spring is absorbed by
the spring so estimate/correct row measurement pairs do not snap the
viewport. Width-driven shrink corrections and large overshoots still
snap immediately.

At idle, with the spring settled (`springToken === 0`) and pinned at the
bottom, the content box height can flip ±1-2px every ResizeObserver delivery when
the fractional sub-pixel total lands on an X.5 boundary under a fractional
device-pixel-ratio (WSLg / HiDPI). The bottom target
(`scrollHeight - clientHeight`) flips with it, and the `contentRO`
positive/negative-delta sync-pins re-pin `scrollTop` to that moving target
on every wobble frame, a self-sustaining ±2px limit cycle (the whole idle
viewport visibly vibrates). The **idle re-pin deadband** breaks it: when no
spring is in flight and `scrollTop` is already within
`IDLE_REPIN_DEADBAND_PX` of the target, the re-pin is skipped
(`idlePinWithinDeadband`, folded into both pin predicates, and since the
Stage-2 extraction this decision lives in `utils/scroll/resolver.ts`,
the controller's pure decision core). It keys on distance-from-target,
not delta magnitude,
so genuine growth moves the target ≥ a line height (gap ≫ deadband) and
pins normally; the `springToken === 0` gate makes it idle-scoped by
construction. During streaming the spring holds its token across
inter-chunk gaps, so an active chase is never touched. Full mechanism + the
capture it was root-caused from:
[`settle-flicker-analysis.md`](settle-flicker-analysis.md). Coverage: the
net-zero `±2px` oscillation test (≤2 `scrollTop` writes with the gate, 24
without).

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

The composer ResizeObserver writes `--composer-height` directly before
observing `'composer-geometry'` on the scroll controller. Waiting for
Svelte's microtask flush would pin against stale layout. Idle composer
geometry resolves to the same same-paint pin as a `'content'`
observation; when live content is inside the spring hold window, or a
chase is already in flight however stale the hold
(`absorbedByActiveSpring`), the live-capable path keeps following the
moving bottom instead of sync-pinning mid-chase.

`overflow-anchor: none` belongs on the outer scroll container (and is
also set on the virtualizer's spacer). Browser scroll anchoring otherwise
fights the engine's compensation targets and the controller's sync-pin.

The pane scroll surface (the chat timeline) draws no
native bar: `.pane-scroll-surface` (app.css) suppresses it and applies
`will-change: scroll-position`, and an `<OverlayScrollbar>` sibling is
the surface's scrollbar with zero layout width in every state, so an
overflow transition can never re-wrap the transcript, and gestures on
the strip state intent through `onUserScrollStart` / `onUserScrollEnd`
(the intent machine's geometric gutter hit test reads
`offsetWidth − clientWidth`, always 0 here by design). The
composited-scrolling hint is why the follow spring's per-frame
`scrollTop` write is cheap: without a composited scrolling layer, every
offset change ran a full main-frame Layerize (~1.1ms × 155/s during
two-pane streaming, 2026-08-25). This retired the
`scrollbar-gutter: stable both-edges` reservation the chat scroller
carried while it had a classic space-consuming bar (the reservation
held the centered column aligned with the composer overlay across the
bar's appearance; with no bar it would inset the column for nothing).

A gutter never transferred to a scroller *inside* the centered column
either: it would inset that box's content relative to the prose above
and below. The activity-run clip suppresses its native bar the same way
and renders the same overlay thumb. See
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

Scroll events do not bubble, but the intent machine's listener is
capture-phase (so it runs before the virtualizer's and can stamp the one
shared scrollTop read on the event), and the capture phase visits
ancestors. `handleScroll` therefore drops any event whose target is not
its own scroller. Without that gate every nested-clip spring frame ran
the pane's untagged path, a forced geometry read against a dirty tree
(bug-report-20260913T200555Z).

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
- **The nested controller leaves `externalContentGeometry` unset** (no
  virtualizer inside a run, so its own contentEl ResizeObserver is the right
  source) and never touches
  `pane.attachScrollController`.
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
  states its intent instead (`pointerdown` → escape, release at the bottom →
  `markAtBottom()`). Event-sourced, per C6.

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

Captures must store the **settled** sizes or the replay restores a
mid-cascade height. They ride two triggers, both routed through one
size-gated persist (gated on `getScrollSize()` so a 60Hz spring does not
re-slice the array): the scroll-position snapshot (`saveScrollSnapshot`),
and the rising edge of `stick.isWarm`, the controller's
"measurement-cascade-settled" signal, which guarantees a final-height
capture for a thread the user views but never scrolls.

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
3. The write claims the navigation (`claimNavigation`), escapes bottom
   follow, and centers the row with `listRef.scrollToIndex(index,
   { align: 'center' })`.

Navigations and viewport holds have separate tokens. A hold (a run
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
(motion under controlled refresh clocks). Pair those with a native visible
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
  `stepJumps`, `fallbackTicks`; the harness `glide` perf meter reports the
  same totals over a run), tick counts (write / sentinel / `selectionPausedTicks`,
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
- `scroll.escape.set`: escape state changes.
- `scroll.spring.selectionPause`: one record per pause session, on the
  first spring tick that re-armed without writing because a selection
  drag crossed the element. The chase summary carries the count; this
  marks WHEN. `springActive:true` with no `spring.tick` writes and no
  such record is a different stall, not a selection.
- `scroll.refreshIsNearBottom`: geometric near-bottom changes.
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

Work backward from the visible symptom to the last relevant
`scroll.contentRO`. The record carries the resolver's decision
(`writeCaller`, `startSpring`, `bumpTargetChanged`, `oscillationRecovery`,
`setIsAtBottom`). If the user intended to stick and a negative delta shows
`writeCaller: null` with `setIsAtBottom: false`, check whether the
resolver's pin predicate should use logical intent (`isAtBottomState`) as
well as geometry (`isNearBottomState`).

Do not fix scroll regressions by adding `requestAnimationFrame`, a second
observer, a length-watching `$effect`, or another `scrollTop` writer.
Encode the failing ResizeObserver/geometry sequence in
`scroll/index.svelte.test.ts` or `scroll.test.ts`, then fix the
controller path. If the regression is two mechanisms interacting (a
write landing inside another program's trip), add the missing op or
starting state to `scroll/scrollInterleavings.test.ts` instead. Its
ops × states product holds the frame invariants (bounded motion, no
counter-chase movement, escaped viewports never move, quiet
convergence) across every combination, so the whole defect class stays
covered, not just the reported instance.

## Accepted Tradeoffs

Nested row overflow is allowed for large subagent, wait-group, and command
output bodies. Focus can jump to `<body>` when the windowing unmounts the
focused row. Syntax highlighting is backend span metadata
(`internal/highlight`); the frontend renders spans over text it already
holds.
