# Viewport design and migration plan

**Proposed, against `b6c294af3`.** For current implementation guidance use
[frontend scrolling](frontend-scroll.md). The [investigation](viewport-investigation.md)
maps the producers, consumers and outstanding questions. This proposal
preserves [C1–C27](scroll-contracts.md) and existing visible behavior.
Paths under `components`, `stores` and `utils` start in `frontend/src/lib`.

Start with [the first window](#1-make-the-first-window-correct-by-construction).
For a surface change, read [the proposed calls](#the-calls-future-contributors-should-make)
and [capture and resume](#capture-and-resume-are-a-pair). For shared changes,
check [movement](#how-movement-is-accounted-for), [rendering](#rendering-and-completion),
[cost](#make-efficient-behavior-the-default) and [proofs](#verification-and-test-retirement).

## Decision

Give each managed scroll element one attachment that accounts for movement
and applies writes. Bind each mounted list or body to that attachment.
Each binding owns one replaceable navigation. A surface knows
*what* the reader should see. The attachment knows what actually moved.
A new message kind should usually change only row data and rendering.

Start in the existing frontend source tree. The common contract is already
shared across independent surfaces. An independently released package would
add a second migration for consumers that ship together. A single controller
with every capability would make a fixed board column pay for chat. Keeping
today's host API would leave the first-frame repair, input cancellation
and exactly-once movement accounting to each new caller.

### Ownership and dependencies

| Owner | May decide or store | Cannot depend on |
|---|---|---|
| Surface and data stores | Stable identities, accepted history, reveal order, which position to keep, which item replaces a removed one, navigation purpose and product feedback | Browser acknowledgement order, a margin value or which observer fired first |
| List geometry in `utils/virtual` | Key mapping, estimates, measurements, prefix offsets, mounted range, preview of the next range and displacement against old rows | DOM reads, scheduling, current pane, follow animation |
| Motion and policy in `utils/scroll` | Arbitration, ownership, inhibition, pin or glide decisions, spring integration from supplied samples | Components, platform detection, timers as proof of movement |
| Browser attachment in `utils/scroll` | Input evidence, live and previously credited movement, native rounding, writes and echoes, clamps, held layout displacement and release | Chat, review, Markdown or data fetching |
| List binding in `components/virtual` with `utils/virtual` adapters | Current row elements, reading reference, spacer and plane, frame conversions, pending correction and navigation for this list | Provider history, item pruning and selection of a replacement comment |
| Renderer and surface adapters | DOM lifetime, sizing, stable text and focus through handoff, explicit completion for the matching render | Writing to a managed ancestor to compensate for its layout |

Keep the pure parts independently importable. Start with `sizes.ts`,
`window.ts`, `keys.ts`, `engine.ts`, `resolver.ts` and `motion.ts`. Isolate
platform types from their inputs before enforcing that boundary. Keep a
one-way dependency from browser and Svelte adapters into these decisions.
Keep the existing ban on imports from stores or components into utilities,
including type-only imports. Pass data in and surface failures to the
caller that owns reporting. See the [frontend guide](../../frontend/AGENTS.md). A small type
check without the DOM library is useful only if the selected roots can
avoid pulling unrelated ambient types into that check.

For a different renderer such as GPUI, carry over the behavior examples,
identity and retention rules, policy inputs and outcomes. Re-evaluate
which geometry and motion work the toolkit already does. The browser
implementation of hit testing, layout margins, observer delivery, frame
scheduling, height limits and compositing should be replaceable together.
A second toolkit implementation or language bridge has no job today.

### Lifetime and capability

Bind a list or a measured body. Only surfaces that use follow acquire the
follow capability. Its activity may change while the same element remains
mounted. Keep the attachment as small as the surface permits.

| Surface | Construction and continuing policy |
|---|---|
| Patch and commit files | Start at the first row. Keep a row on resize. No spring, Markdown warm-up, history or long-lived telemetry. |
| Pulls and review diff | Start at the first row unless restoring. Pulls keeps zero at start. Diff can hold a focused editor and sticky heading. |
| Board and backlog | Preserve offset. Expose a client-coordinate slot lookup and authored drag displacement. Skip reading hit tests. |
| Chat, subagent clip and CI log | Acquire follow. Seed a fresh tail when required. Resolve opening or restoration explicitly. Only logs need the long-list range planner here. |
| Activity run and task tail | Measured body with live following. A run can settle mid-gesture. Keep input and outstanding travel through that transition. |
| Review conversation | Measured body, hold a surviving card. Keep its visible offsets and order through close, release on subject change. |

A keyed list can disappear while the scroll element and its controller
survive. Capture the old place while valid, stop navigation and observation,
then return any held displacement through the old writer while still attached.
Only then install the new binding and allow its first placement. A later
cleanup for the old binding cannot settle or detach the new one. A transient
hide needs a fresh box on show. A switch to another thread needs the new
thread's opening policy. Removing the element ends both lifetimes,
including listeners, outstanding observations, retained DOM and scheduled
callbacks. Use the existing attachment cleanup and lifetime helpers.

## The calls future contributors should make

The following shapes illustrate proposed boundaries. Keep the implementations
private to the relevant adapters. Use the surface's real key type throughout.
An index is valid within a synchronous read. An asynchronous destination
travels by key. A caller with an index can have the list resolve it immediately.

```ts
type InitialEdge = 'start' | 'end'
type Opening<Place> = InitialEdge | { resume: Place }

type Correction = {
  kind: 'head-splice' | 'remeasure-above'
  delta: number
}

type NavigationResult =
  | { kind: 'landed', edge: 'start' | 'end' | 'interior' }
  | { kind: 'cancelled' | 'missing' | 'unresolved' }

interface ListView<Key> {
  reveal(key: Key, align: ScrollToIndexAlign, signal?: AbortSignal): Promise<NavigationResult>
  pointAt(clientY: number): RowPoint<Key> | undefined
  geometryAt(index: number): HeldGeometry | undefined
}

type RowPoint<Key> = { key: Key, index: number, localY: number, size: number }
type HeldGeometry = { offset: number, size: number, source: 'estimated' | 'measured' | 'exact' }

interface Resumable<Place> {
  capture(): Place | undefined
}

interface MeasurableRows {
  remeasure(signal: AbortSignal, select?: (index: number) => boolean): Promise<'committed' | 'cancelled'>
}
```

- Keep arithmetic inside the binding. A branded number cannot prevent a
  destination going stale between layouts. Compute placements after
  returning held space. Expose specific commands for start, end, reveal,
  scrollbar fraction and drag. Limit explicit remeasurement to the chat
  binding where history and run toggles need it. Keep follow, drag and
  persistence methods off callers without those capabilities.
- Geometry access is required. Absence is a result for a row outside the
  held range. A held row exposes its viewport offset, size and whether it
  is estimated, measured or exact. No `holds` then throwing lookup, no
  zero sentinel. Use the same reconciled view for immediate
  range queries such as paging and the nav rail. Convert client coordinates
  once, including clip inset, header and held displacement. Avoid building
  a new snapshot of every key for a hit test.
- Reconcile before answering **current** queries, even within the same
  Svelte flush. Give the range planner a separate read-only view of previous
  keyed sizes and survivors. It cannot call a current-index query while
  computing the next held range. Replace the incidental `void list.getTotalSize()`
  synchronization in `LongListVirtualizer.current` with that explicit boundary.
- The binding owns supersession, qualifying reader input, removal and
  detach even when the caller supplies no signal. A surface can additionally
  withdraw a find or restore. One cancellation reaches the pending range
  request, post-flush target lookup, placement, convergence and any focus
  action. Re-check at each asynchronous boundary. Cancel before planning
  and the old range remains. After a committed move, stop refining it
  without pulling the reader back. Resolve each request once. Keep focus
  on the current owner unless the matching destination has mounted and
  the request still owns focus. A timeout can end the attempt as unresolved.
- Reuse existing synchronous navigation for held keys. Avoid introducing
  promises on wheel, measurement or animation paths. Allocate an asynchronous
  outcome only for an operation whose completion matters. Model a missing
  key in *loaded* data separately from the surface's decision to load more.
  Propagate load and render errors through existing user-visible state.

For example, a new review find result supplies a file/line key and a
withdrawal signal. It receives a landing or a reason it could not land.
It should never need to wait a tick, subtract a margin, run a corrective
scroll, or retry focus for four frames. A board action calls `pointAt(clientY)`,
compares `localY` with half the size, and limits insertion to actual cards,
including the gap after the last card before unread placeholders. The board
owns that product rule. Its drag capability provides `scrollByDrag(dy)`.
A new chat row defines its stable identity, estimate and presentation. Add
a reading marker only if replacement changes the visible reference in a
way the row measurement cannot explain.

### Capture and resume are a pair

For a restorable list or measured body, require the same place type at
capture and opening. The surface supplies the identity policy and owns
the saved value outside the mount. The binding captures in logical
coordinates while the view is valid. Publish on meaningful changes and
before relinquishing a still-valid view. Keep the last valid value if an
ancestor removes the subtree first. A zero read after teardown cannot
overwrite it. Do not save DOM references or unlock an old restore on a
new scope.

| Scope | Place carried across closure | Resume rule |
|---|---|---|
| Chat | Bottom or item identity and depth, scoped to the thread | Resolve the current projection after loading, including a grouped member. Reader input withdraws placement. |
| Review diff | File, line and displacement | Resolve the key before moving the held range. Preserve the focused editor separately. |
| Conversation | Visible card offsets and order | Reopen at a surviving visible start where possible, then the straddling card. If none survive, use the next surviving place in the old order or the earlier end. Keep the feed in the review store because the outer virtual row can disappear. |
| Activity run | Follow status or logical position within that run | The binding subtracts held displacement. Keep the desired position through a temporarily short range until it fits, the reader intervenes, or the binding ends. |

A binding accepting `Opening<Place>` also provides `Resumable<Place>`.
A list without saved positions accepts only `InitialEdge`. When just the
binding changes on a live element, the attachment can sample the existing
position internally.
A raw position from a previous held range is never a durable destination.

## How movement is accounted for

The central rule is that observing travel twice must have the same effect
as observing it once. Intent can learn about it later than layout does.

1. **Input.** Classify wheel, touch, keys, scrollbar and explicit actions
   at the owning element. Reuse the existing nested-consumption and editable
   target rules. Navigation cancellation, follow escape and protection of a
   native step use different evidence. A tap can protect a reading baseline
   while follow continues. A nested gesture can transfer when the outer
   scroller actually moves. Selection can inhibit motion without changing owner.
2. **Observation.** The attachment samples before a mutation or on a native
   event. Advance the movement observation once. Keep the last position
   credited by intent separately. Distinguish authored readback, possible
   clamp, elastic overscroll and ambiguous delayed writes using the ledger.
   Never count an authored echo as travel. Preserve the event-time reading
   for later consumers even if an earlier listener writes in the same event.
3. **Planning.** Use the signed reading depth relative to the old row start.
   Classify against old sizes before updating them. Fully preceding rows
   contribute once. Keep separate rules for hidden prepends, measured crossed
   rows and a reference inside the current row. Preview the next window at
   the predicted offset to keep survivors mounted. Export only the kind and
   distance of a correction. Merge distances retaining head-splice precedence
   and the first pre-layout mark.
4. **Commit.** Publish spacer and row positions before delivering a correction.
   Take the pending value once. Include travel since planning, account for
   any portion already clamped, and compute the target in the current frame.
   A measured body that sampled *after* a clamp must not subtract it twice.
   A relative shift and an explicit placement have different authority.
   Preserve pending work across follow frames. Discard the former reading
   point and obsolete work on an explicit placement. Home abandons the line.
5. **Native motion.** When a write could terminate a browser animation,
   represent the displacement in layout. Outstanding upward pixel distance
   is independent of absolute positions. Require travel before allowing
   subpixel tolerance. Preserve room at the start, the physical edge rule,
   no-travel input and late ends belonging to a prior write. A release clears
   the margin and applies the full remaining shift synchronously. Keep native
   scroll end, explicit takeover, range and lifetime events as evidence.
6. **Readback.** Reconcile the actual landed offset even if no event follows.
   Report the applied displacement to convergence or cancel it on redirect.
   A refused write must not advance the expected destination. Update the
   reading reference from the committed layout. Notify observers in the
   same coordinate frame that is visible.

Keep the following distinct inside the attachment as long as they can
legitimately differ. They can share storage only with a proof at every read.

| Observation | Counterexample to merging it |
|---|---|
| Requested upward distance and applied travel | Two overlapping notches, fractional requests, an application shift before its echo |
| Latest observed position and last position attributed to input | Activity clip moves from 521 to 130 before paging arms. A new 120 px wheel owns only the next 120 px. |
| Live sample, ledger position and pre-change mark | Resize sees travel before capture. A shrink clamp then lands between planning and commit. |
| Visible row depth and physical offset | Prepend, header change or release translates both the row and the offset. |
| Follow ownership, permission to write and motion still armed | Selection, a pause, a live chase at rest and explicit restoration |

For a held list let `s` be physical scroll top, `h` header height, `m`
signed layout margin and `r` the row start in list coordinates. The
screen offset of its start inside the viewport is `h + m + r - s`.
A prepend increasing `r` by 300 can reduce `m` by 300, leaving that
offset unchanged. A later release increases both `m` and `s` by 300.
Subtract actual reader travel separately. At a clamp, use the portion
that landed. Exclude the mounted plane's local origin from this equation.
It is an internal rendering transform.

The three existing owners should cease computing `noteTravel` increments
themselves. Preserve their distinct attribution rules. Move ordering into
the attachment before trying to retire `eventObservation.ts`, the layout
registry or `staleTop`. Remove the event bridge once all consumers use
one captured observation. Remove the registry once every takeover has
the attachment. A stale read can still exist with only one writer.

To decide whether the stale-value test can go, compare it to recorded
observation order in a disposable build. Include a new observation equal
in value to the old one, 20 px travel seen before the event, a shrink
clamp before commit, a delayed event and an explicit reveal. The ledger's
`knownTopSeq` tracks **non-clamp** commits. Account for clamp order
separately. Check each divergence against visible travel, attributed input
and the actual landing. An old and a new implementation agreeing only
establishes equivalence for that trace. Remove the field when a single
observation path makes the stale read unreachable, or keep the necessary
ordering information locally.

## Rendering and completion

Preserve independent evidence across a flush. A single cause such as
`append` cannot describe a history installation, a new live item, a width
change and a shrinking diagram arriving together.

| Who knows first | Publish | Valid through |
|---|---|---|
| Store accepting data | Scope, switch generation, install or replacement, live changes eligible for presentation | Current data generation. A switch invalidates old requests. |
| Projection and reveal owner | Which accepted rows reached this surface and which are withheld | Matching projection. A grouped or withheld row may cause no new DOM. |
| Binding | Splice, reorder, changed sizes, old reading reference, explicit remeasurement completion | Matching reconciliation and commit, including unchanged totals |
| Browser adapter | Current content box width, viewport, clamp and input evidence | Observation in the applicable frame |
| Renderer | This representation has adopted this prefix, or failed or been superseded | Matching source and mounted sink. A later resource may resize it. |

Keep facts local until one changes a decision across a boundary. Coalesce
a burst by binding and flush. Do not build an event log or attach cause
records to every token. Publish structural facts before geometry can race
them. Keep the normal geometry callback deduplicated. Complete an explicit
remeasurement separately after the matching rows have reported or left and
the spacer and correction have committed. Include rows added during that
request. Cancellation releases its resources and cannot report success.

Preserve the decision order in `resolveContentDelivery` and
`resolveEngineCompensation` as separate decisions. First geometry can
pin a following view. Later deliveries respect pause and reader ownership.
Apply head displacement even during a chase. Redirect an above-row
remeasure only when the existing warm, follow, distance, spring and append
conditions allow it. An append can require a glide even if total height
fell. Reflow and reduced motion affect that choice. Reconnect catch-up
has its own eligibility and distance policy. A clamp that returns to a
parked target needs evidence of that clamp. A matching distance alone
can also be a prepend.

### What can disappear

| Candidate | First experiment | Keep if the experiment fails |
|---|---|---|
| Frame and 32 ms nudge in `threadPaneScroll.svelte.ts` | With independent commit evidence, suppress the second probe. Open, switch and append during hidden frames, catch up on visibility, change an inner clip with no outer growth, then grow after a delayed resource. Count missed and duplicate follow decisions. | A bounded liveness trigger for the specific missing observation. It cannot certify a render. |
| Structural hint expiry and reflow windows | Tie append eligibility to a specific projection and commit. Separately delay an island after width change and after a real append. Test shrink with a newer bottom ahead. | The existing classification if no owner can distinguish late effects at decision time. A first measurement alone cannot decide this. |
| Frames while parked in `spring.ts` | Keep armed policy state, integrate elapsed decay on wake, trace every current reason to wake. Compare a long provider pause, rapid bursts, drag, a missed echo, shrink and regrowth, reduced motion and reconnect. | Parked frames when no other signal can meet the same delivery order. Never equate a parked chase with an inactive one. |
| Repeated renderer microtasks and frame retries | Trace `threadAssistantReveal`, `streamingAssistantLiteralOwner`, `ChatMarkdown`, `islandSettled` and `renderedHeightMeasurement`. Use adoption or disposal of the actual successor at each handoff, including multiple sinks and aborted renders. | Each ordering edge needed to keep visible text, interaction or a usable measurement. |
| Browser tiling control in `MessageTimeline` | Isolate the existing 2049 px WebKit rule with its clip and true row width. Compare short streaming, threshold crossings, terminal release, hit testing and graphics footprint with and without it. | A local renderer optimization where the measured cost justifies it. Other surfaces should not inherit a width override. |

Keep bounded queue delivery, intent freshness, animation integration and
visual feedback on their own clocks. The 180 ms reader idle path also
retires unacknowledged writes. Removing that clock requires an answer
for writes with no echo. Do not reintroduce a clock to end native motion.

## Migration order

Each numbered change can ship with current behavior intact. Carry the
specific proof and delete the displaced code in the same change. Keep
one writer throughout. Do not run two controllers against a live element.

### 1. Make the first window correct by construction

Start with `utils/virtual/engine.ts#currentWindow` and the existing host
construction in `utils/scroll/list.ts`. Separate the opening policy from
the steady-state anchor. A fresh standalone list starts at zero. A resumed
element supplies its actual position. A following view retains its current
tail seed until placement. Keep an explicit restore in charge of its first
visible landing. Select the outer held range and inner window consistently.
Verify the CI log's own tail positioning when the complete log exceeds the
held limit. A change to the inner seed alone cannot address that case.

Use the long-list browser harness **without** its setup revalidation.
Check first mounted keys and viewport coverage before any scroll or
repair. Cross an oversized list with small test limits. Include a zero
height first box, first resize, an empty list receiving data, exact and
estimated rows, a reused element at nonzero offset, a saved diff and a
keyed replacement. Check hidden-to-visible and split resize separately.
Revert the seed to demonstrate the wrong first range. Remove the redundant
initial corrections in patch and commit lists. Split initial work from
show, size and restore work in the other four. Let the binding handle a
zero-to-positive box transition. Compare a compact route switch that keeps
a positive box, a hidden tab and a same-size remount. Where visibility
changes without resize, use the existing activation signal. Retain necessary
box reads.

### 2. Give navigation one cancellation owner

Use the same standalone boundary across all six lists. Supply a real input
revision internally. Reuse the existing controller evidence for following
lists. Reconcile the input rules in `readerInput.ts`, `layout.ts` and
`intent.ts` before sharing listeners. Include a gutter press with no prior
motion, a middle-button press, an overlay grab, horizontal input, keyboard
input outside editable fields, touch drag and nested consumption. A layout listener alone misses some of these.

Run `longListVirtualizer.browser.test.ts` through the production host without
a supplied revision. Deliver input after queuing an off-range reveal and
before the next read of `held`, after planning but before placement, and
during convergence. Use a controlled ordering in the browser test. Verify
which intervals are reachable with real input, including an outstanding
find being withdrawn. Require no stale range, write or focus transfer.
Repeat with a newer command to the same key, reordering and teardown.
Exercise `review-find`, `pulls-page-find`, board dragging and CI log Home/End.
If two stages are indivisible in the real path, remove the redundant check
at that boundary instead of simulating a race there.

### 3. Separate displacement from placement

Change `EngineCompensation` to export only kind and delta. Keep the private
preview in `engine.ts`. Move conversion to a current destination into the
binding and adapt both host kinds, resolver inputs and navigation readback
together. Preserve relative platform writes. Cover header plus prepend,
a measured shrink clamped before the write, travel between plan and commit,
multiple corrections of opposite signs, a spring step between them, a
refusal, a redirect and an explicit placement. Compare visible line,
mounted keys, intended motion and actual readback. A unit case expecting
an absolute engine target can retire once its window and delivery behavior
are covered. Remove the unused controller method `canConsumeWheelDelta`
after rechecking all consumers. Keep the nested consumption predicates.

### 4. Own all effects on each managed element

First use the current ledger and layout implementation behind the
attachment. Move standalone placement, the three direct diff holds in
`restoreAnchor` and `restoreFocusedEditor`, board and backlog edge scrolling,
overlay measurement and scrollbar placement through it. Classify editor
preservation as a hold, opening as a placement, and drag as deliberate
navigation. Check selection, IME, sticky headings and implicit focus
scrolls. A browser can move an ancestor without a direct assignment.

Check the review section and its enclosing diff together for fragment
links, thread jumps and editor focus. Request movement from each owner
only where the product calls for it. Scope a fragment jump to its own
body. Test an inner body that has no room to move. Unrelated local
controls in the [writer inventory](viewport-investigation.md#writers-outside-the-virtualizer)
stay outside the attachment.

Next consolidate pre-mutation and event sampling across controlled lists
and measured bodies. Keep the current cheaper path for surfaces without
follow. Verify controller swap, stale cleanup, nested activation, clip
handoff and conversation close, delete, hide and reopen. Prevent a stale
binding from writing even when cleanup and replacement run in reverse
order. Retire obsolete host callbacks and global lookups when their final
consumer moves. Re-run real gestures before simplifying the ledger.
A script replay can check arithmetic but cannot establish native timing.

### 5. Replace inferred completion one producer at a time

Give explicit measurement an outcome. Migrate both history reconciliation
and the run-toggle pause, including a same-height replacement. Then
separate structural publication from geometry. Take the experiments above
one at a time. A change that alters an animation, opening visibility or
the choice of landing is a product decision. Keep renderer-specific work
behind its adapter. Preserve the earlier delivery path until its replacement
is proven in an isolated comparison, then remove it in the shipping change.

### 6. Simplify the leaves independently

These changes can proceed independently after establishing their own
baselines. They do not require migrating every scroller.

| Work | Smaller contract and deletion candidate | Proof before accepting |
|---|---|---|
| Payload expansion | Registry builds a typed identity and owns acquisition and release. Distinguish pane-backed and local use at construction. Remove duplicate option parsing, `unknown` and missing-method branches from the hook when all hosts and fixtures satisfy the contract. | Expand, update version, promote, unmount, remount, disable and change scope. Preserve deliberate expansion and release prior data, including on error. |
| Scoped history reads | Determine whether a resource needs the value after applying it. Deliver transient results only where no consumer reads the retained copy. Keep generation, failure and recovery in the existing entity owner. Audit every consumer before changing shared entity semantics. Keep chat policy in the window resource. | Inspect retaining paths and unique bytes before and after refresh and release. Race an invalidation, live mutation, lost connection and scope switch. A page must not overwrite accepted live text. |
| Structural rows | Keep only identity and fields that affect structure in the projection when current content can be resolved directly. | Change text alone, then change grouping, promotion and removal. Count re-evaluations. Preserve completed history, selection, search and fallback content with no live source. |
| Backlog and long lists | Provide section boundaries during existing model construction. Reuse offsets or key buffers only with explicit ownership of previous and current views. | Check drag slots and sparse paging at both edges. Compare ordinary suffixes, appends and reorder. A mutated previous key array can silently corrupt survivor mapping. |
| Size priors and caches | Partition invalidation by actual width, typography, expansion and content. Reuse a valid measured height. Discard obsolete references when scope changes. | Verify a cold miss, reuse, width change, edited row, stale persisted data and eviction. Measure retained bytes including detached DOM and graphics separately. |

## Make efficient behavior the default

Set budgets in terms of work the owner can prevent. Establish the elapsed
time and memory baselines before deciding whether to change a hot path.
The table gives targets for the proposed design.

| Operation | Target for ordinary use | Evidence against a proposed change |
|---|---|---|
| Read one scroll event | One accounting pass per element, mounted work proportional to the active range, no full data projection or broad reactive publication | Duplicate observations, new synchronous layout after a write, a cost increase with longer offscreen history |
| Read through an asynchronous resize | Retain a usable reference to the current row while moving. Skip hit tests for exact rows and ordinary bottom follow. | A late image, diagram or crossed row moves a visible line. `scrollend` alone comes too late to sample old layout. |
| Append one text fragment | Work tied to the changed suffix or open Markdown block. Preserve unaffected text nodes and table rows. | Rebuilding a key array, flattening the full body repeatedly, reparsing sealed blocks or retaining every intermediate prefix |
| Append or splice rows | Reuse unchanged keys and measurements where the mutation is known. Pay for a permutation only on a genuine reorder. Keep a correct general path for arbitrary snapshots. | Copying the existing prefix on each tail change dominates a long replay, or an incremental update invalidates survivors |
| Idle, suspended and closed views | Only required wakeups. Cancel superseded work. Drop references held by detached bindings. Retain deliberately loaded content at its data owner. | Per-frame work on quiescent panes, live detached nodes after repeated close, or a faster switch caused by keeping every old scope |
| Trace and test | No frame-by-frame diagnostic allocations without a consumer. Keep instrumentation optional. | Losing the start of a chase when `beginGlideRun` attaches mid-flight. Inspect `ChaseCadence` and `glideMeter.ts` before moving allocation to harness startup. |

Measure a candidate against its parent with matched builds, seed, input,
viewport, scale, refresh rate and visibility. Run paired trials on the
same engine, alternating order. Keep raw per-run results, report spread and
separate cold and warm cases. If noise obscures a difference, leave the
cost claim open. Do not trade reading accuracy or retained user history
for lower numbers.

- Use [the performance rigs](../../e2e/rigs/README.md) with isolated mock
  fixtures. Compare one pane to several concurrent panes, constant visible
  size with increasing history, a long open block, large tables, repeated
  jumps and a long quiet turn. Use `coldload`, `sendlag`, `glide` and
  `storm` where applicable. End visible-work measurements after reveal drains.
- Compare time to first usable viewport, input to movement, high-percentile
  frame gaps, worst reversal, total travel, empty coverage, commits, rows
  visited, layout reads, allocations and bytes. Capture traces separately
  from uninstrumented timing. Inspect layout invalidation before replacing
  a read. A rectangle read alone does not prove a forced layout.
- Use `churn` for repeated open, stream, switch and close cycles, and
  `heapsoak` for passive uptime. Compare peak, steady use and retained
  memory at equivalent endpoints. Track live listeners, mounted nodes,
  leases, pending promises, cache entries, heap retaining paths and native
  graphics footprint separately. Forced collection can distinguish garbage
  from live objects. It cannot establish normal peak usage. A drop in
  graphics memory on one workload cannot establish a long-term bound.
- Use stable operation counts for deterministic regressions where possible.
  Keep machine-sensitive comparisons in the rigs. A speedup confined to
  a harness with different rendering or scheduling does not justify a
  production change.

## Verification and test retirement

Use [existing test isolation](../specs/testing-harness.md) and the
[frontend guide](../../frontend/AGENTS.md). Select obligations by affected
behavior, including sibling surfaces. The names below are starting points
in the existing suites.

| What can still break | Least expensive useful proof |
|---|---|
| Offset math, zero estimates, order, range, mixed changes and motion | `utils/virtual` engine, sizes, window and held-row tests. Use the real resolver, ledger, layout and `scrollInterleavings.test.ts`. Feed fixed sequences of observed travel, clamping and partial echoes. Compare with an independently computed visible line. |
| Svelte flush order, teardown, equal-height measurements and focus | `components/virtual` long-list, timeline and measurement-barrier browser suites. Mount the real host. Gate observer delivery or the request before flush. Check the first window as well as the endpoint. |
| Nested ownership and handoff | `activityRunScroll.browser.test.ts`, `activityRunTailHandoff.browser.test.ts`, `activity-run-window`, `review-conversation-live`, `review-editor-relocation` and compact equivalents. Check both inner and outer movement, same card and focus. |
| Renderer identity, reveal and retirement | `ChatMarkdown.directRevealSelection.browser.test.ts`, `ChatMarkdown.retention.browser.test.ts`, `AssistantMessage.streamingHeightFloor.browser.test.ts`, `rowPromotion.browser.test.ts`, `stream-switch-return` and `send-confirmation`. Include a backward selection and an unfinished block. |
| Paging, restore, reconnect and remote order | `threadTimelineWindow.svelte.test.ts`, `threadWindowSupersede.svelte.test.ts`, `timelineRestoreJump.svelte.test.ts`, `timeline-reading-position`, `timeline-refresh-jump`, `compact-reconnect-scroll`, `review-large-diff` and `review-ci-large-log`. Force competing replies at the transport or store owner. |
| Delivery order and browser effects | `timeline-wheel`, `scroll-dpr`, `pane-keyboard-scroll`, `compact-reader-stop-scroll` and relevant mobile WebKit projects. Verify affected native paths under the [scroll diagnostics](frontend-scroll.md#diagnostics), including GTK and WKWebView for wheel changes. Check Windows, connected clients and mobile shell when their behavior is involved. |

Keep a small set of discriminating native scenarios. Include uninterrupted
and phased travel through multiple cold pages, a wheel between a write
and its echo, a delayed first scroll, resizing before and across a row
boundary, a nested clip that moved before activation, and gesture
takeover. Assert the identity and movement of visible text, no gaps in
coverage, no residual displacement after release, and the expected final
range. Compare to the engine's uninterrupted control where acceleration
changes distance. Check a quiet reader and a live append separately.

Native evidence has limits. Test markers can receive their own layers.
Compare unmarked text and independently check any production animation.
Unavailable presentation samples are unknown. Matching model and later
presentation content cannot prove scanout. A native event rounded to an
integer cannot prove fractional trackpad behavior. Keep fractional
arithmetic and observed fractional-input browser cases. Without a native
scroll-end event, displacement can persist to takeover, the range edge
or detach. A key or under-travelling step at a held start may be shortened.
Do not use elapsed silence to improve a test result.

### Replace duplicate setup without weakening proofs

1. Keep construction and mutation private. For residual rules, extend
   `architecture.test.ts` and `scrollContracts.static.test.ts` only where
   they can identify the forbidden dependency or writer accurately.
   Scope checks to managed elements. A blanket ban on scrolling inside
   components would catch independent controls and miss focus defaults.
2. Use a real owner and a controllable external boundary. Twelve files
   declare `class FakeSmoothingClock implements SmoothingClock` at the
   baseline. Consolidate compatible variants around
   `frontend/src/test/helpers/smoothingClock.ts`. Preserve one delayed frame
   versus many ordinary frames over the same duration. Keep clocks and
   panes per test, remove registrations in teardown and verify no pending
   callbacks leak to another case. Reuse the existing pane and browser
   frame helpers before adding a fixture.
3. For each migrated case name the wrong behavior that could still pass
   cheaper checks. Demonstrate the retained test fails under that fault.
   Remove assertions of deleted wiring, duplicate setup and tests that only
   restate construction rules once unchecked entry paths are closed. Keep
   boundary tests for persisted values, browser order and actual rendering.
   Use a failing ordering or gate instead of retries and longer sleeps.
4. Compare time to a reliable answer, isolated and in the affected suite.
   Record setup, execution and teardown separately. Reorder cases to expose
   shared state. Remove temporary differential probes after the owner has
   changed. Update the existing contract references with their replacement
   proofs. Avoid a second permanent suite mirroring the previous design.

## Handoff

Begin with the first standalone window. The decisive check is a correct
first range with no setup repair, plus unchanged resume and follow
landings. Preserve those landings before removing any caller repair. Navigation cancellation can proceed independently.

For subsequent backend work, use the same method on a single observable
operation. For example, follow an older-page request from its database
cursor through composition, transport, concurrent live updates, acceptance
and eventual release. Show which owner can prevent a stale commit and
which consumers can stop checking it. Count rows scanned and bytes
retained as well as query time. Keep data durability and provider-specific
recovery decisions with their current owners. The viewport should neither
decide storage policy nor become a second history model.

As changes land, move surviving contracts into their existing owners,
delete completed proposal sections and remove both proposal documents
once exhausted. Routine maintenance should remove an obsolete path and
its fixtures in the same change that makes it unnecessary.
