# Virtual lists

Use this guide when changing the mounted rows, their measured positions
or a list's navigation. The [scroll controller](scroll-motion.md) owns
permission to move a following surface. The caller owns which data to load,
how to group it and which item to restore.

## Choose the range and host

[`TimelineVirtualizer.svelte`](../../frontend/src/lib/components/virtual/TimelineVirtualizer.svelte)
mounts a window of rows and represents their full height with a spacer.
Use `LongListVirtualizer` when the data can exceed a browser's element
height limit. Its handle takes indices in the full list, even though only
a contiguous part of that list has scroll offsets. Neither adapter fetches
data. The fixed-height `shared/VirtualList.svelte` has a separate focus
and active-descendant contract.

| Surface | Host and behavior |
|---|---|
| Chat, subagent clip, review CI log | `stick.attach(scroller, 'virtualizer')` with `stick.virtualizerHost`. The controller owns follow and supplies accepted positions. |
| Review diff, patch lines, commit files | `standaloneScrollHost` with `row` preserves a surviving reading row. |
| Pull requests | `row-or-start` preserves the start when already at the top and the reading row elsewhere. |
| Board and backlog | `offset` keeps the physical position through data changes. Drag edge movement uses the host's `dragBy`. |

Connect the list and scrollbar to the same host. The scroller and a keyed
list can mount in either order. `createListBinding` establishes the write
recipient before subscribing because a geometry replay can move the view
immediately. A replacement settles the old range with the old writer,
disconnects it and replays the new geometry without replacing input listeners.

A surface can override `followsBottom` on the controlled host.
`SubagentBodyClip` keeps the bottom edge in charge during a layout pause.

Standalone lists use the element's actual offset at their first sized
viewport. A controlled list seeds the tail until a scroll event, a reading
placement or explicit revalidation supplies a position. A bottom pin
may precede the spacer's final height and keeps the tail seed. A placement
mounts its destination on receipt, before a browser scroll event. Follow
steps preserve pending corrections.

Keep mounted lists measurable while covered. Use an invisible, inert
layer and pass `shown` to `LongListVirtualizer`. A compact list can reappear
without a resize. Keep [Find](pane-find.md) and keyboard commands on the
visible region. A `display: none` ancestor can make the browser clamp the
scroll position and prevent measurement of changes under the cover.

## Data, geometry and rendering

The [engine](../../frontend/src/lib/utils/virtual/) works in offsets from
row zero. `listPosition.ts` translates between those offsets and the
scroller, including the header and any [held layout
margin](scroll-motion.md#native-travel-during-layout). Keep the arithmetic
in the modules checked without a DOM by
[`tsconfig.viewport.json`](../../frontend/tsconfig.viewport.json).
`ListViewport.svelte` provides a stable width for wrapping rows.

1. Reconcile data by key before a handle answers in index space. A frame
   callback can read after a data change but before Svelte renders it.
   Use only `heldHeight`, `heldPosition`, `measuredSize` and `keyAt` when
   planning the data itself. They describe the last held rows without
   reading back through the plan.
2. An appended key sequence can extend the index. A reorder or head change
   reuses measurements by surviving key. Keep estimates consistent with the
   cached offsets. A change to an estimate callback cannot silently change
   the value of a latched size.
3. The reconciled index identifies the structural change until the adapter
   commits it. `plane.ts` projects just the mounted rows relative to a
   nearby origin. Preserve a surviving row when rebasing. Ordinary movement
   can reuse the plane and the unchanged row layouts.
4. Pair each item with its layout at the keyed each block. A leaving row's
   cleanup can read the old version of its props. A direct read through a
   derived array there can replay reconciliation or range planning against
   old data. The paired entry is the row's complete snapshot. Text edits
   should update the edited item without projecting geometry. An edit
   outside the window should return the same mounted array.
5. `VirtualRow.svelte` registers variable-height rows. Contain margins
   within the row. Keep padding and borders off the measured wrapper so its
   content height and a rect measured for navigation agree. The spacer sets
   the range. The mounted plane is only a rendering of nearby rows.

### Measuring and publishing

Use the boxes in the shared ResizeObserver delivery. Ignore a hidden 0 × 0
box. A synchronous visibility query per row can force layout while streaming.
Batch measurements. In `listPosition.commit`, decide how much movement
to hold before changing the spacer height. A layout read after shrinking
the spacer can clamp the reader before the held margin takes effect.
Commit the final range before writing the position and publishing geometry.
If a measurement changes the window, registering the new rows in
the same resize delivery can create a loop. Observe them on the next frame.

The sample contains content height, wrapping width, viewport content-box
height and measurement evidence. Wait for viewport measurement. On an
explicit recheck, subtract vertical padding from `clientHeight`. Composer
clearance contributes to both sides of the scroll range. When only content
grows, the controller can round the two heights separately and reuse the
known position. A shrink, reflow or changed viewport can require a live
range read. A [shift at unchanged height](scroll-motion.md#resolve-geometry-after-layout)
still needs a follow decision.

`holdForRowMeasurements` lets a caller keep a layout hold through a fresh
measurement. Rows can enter or leave while a request is open. A report at
the same height still counts. Complete after the rows have reported or
left and the resulting window has committed. Aborting or destroying the
list also settles the wait. The caller can release its hold in every case.
Use the caller's lifetime to decide whether further action is allowed.

## Reading through a resize

`readingAnchor.ts` tracks a point just inside the visible top of the
scroller. A following view usually needs no hit test. Sample at touch
contact so the first drag can survive an intervening resize. An exact row
needs no internal reference. For a variable-height row, the line can move
even if its top stays fixed.

- Sample inside the visible part of the row. In a gap between paragraphs,
  preserve the following block and keep enough information to cross the
  preceding one when moving up. On a width change, preserve proportional
  depth through the block.
- Measure travel as the change in depth inside the row. Releasing a held
  margin or shifting earlier rows can change `scrollTop` without changing
  that depth. When scrolling upward crosses rows that have resized ahead
  of their measurements, retain the earlier reading point until the
  engine catches up. Resolve its index again after a prepend.
- Count a change above the reading point in full. Inside the reading row,
  measure the surviving block's displacement from the row top. Bound the
  new point to the row. Changes below can cancel or outweigh changes above,
  so the total height change gives neither the direction nor the distance.
  Advance the reference after each measurement.
- Watch DOM changes only in the sampled row. If its height stays the same,
  recheck movement at or above the point. In a table, a later cell can
  change earlier column widths. Leave actual resizes to the shared batch.
- Track text inside a nested scroller while it fits. Once it overflows
  vertically, track the outermost scrolling box in the row. Recheck
  ownership at measurement because a new scroll range and the first
  scroll can both precede the scroll event.
- Mark recycled descendants with
  `data-reading-anchor-unstable`. An open Markdown list or table can expose
  its finished rows through `readingPrefix.ts`. Invalidate a row before
  rewriting it, even when its DOM elements survive. For a stable host
  that replaces its contents, use `data-reading-anchor-reflow`.

Check the position of the original text independently of the controller's
scroll offset. See `readingReflow.browser.test.ts` for opposing changes and
`activityRunAutoCollapse.browser.test.ts` for a fold during a wheel gesture.

## Navigation and focus

Use `scrollToIndex` to follow a row by key. For a sort that must stay at
zero across a prepend, use `scrollToStart`. To reveal a mounted descendant
of a row, `scrollToElement` can account for an inset or choose the nearest
edge. Opening a disclosure may have resized the row before its observer
fires. Publish that measured height before placing the descendant.
Pass a function for a destination that needs geometry after range restoration.

A jump across the held range saves the key and input revision. Check the
revision before moving the held range and again after the flush. Each
convergence pass resolves the current index. Withdraw if the key left,
the position changed independently or the input revision changed. Choosing
a reading anchor and explicitly starting to read both withdraw an older
jump even without movement.

For keyboard navigation, await `scrollToRowForFocus` with the request's
abort signal. It waits for a mounted key through range changes and the
first measurement. Check the request and the focus owner on return, then
use `focus({ preventScroll: true })`. A later Tab or click may already
have transferred focus.

For coverage, start with `timelineVirtualizer.browser.test.ts`,
`longListVirtualizer.browser.test.ts`, `measurementBarrier.browser.test.ts`
and the affected surface. Use `timeline-reading-position.spec.ts` for
line stability and `timeline-wheel.spec.ts` for native travel.
