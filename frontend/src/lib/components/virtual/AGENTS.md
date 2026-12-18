# components/virtual/

This directory adapts the surface-agnostic windowing engine in `utils/virtual/`
to the DOM. Chat and review surfaces share it.

`TimelineVirtualizer.svelte` binds the scroller, measures rows and applies
spacer and row geometry. `utils/virtual/listPosition.ts` owns scroller
coordinates, corrections and index navigation. `utils/virtual/readingAnchor.ts`
tracks the reading point across layout changes. `utils/scroll/layout.ts`
coordinates content shifts with native gestures. `ListViewport.svelte`
provides a stable width for lists with wrapping rows.
`VirtualRow.svelte` mounts one row and registers it for measurement.
`LongListVirtualizer.svelte` wraps the virtualizer for lists that can
exceed the browser's element height limit. It supplies a contiguous range
of rows that fits (`utils/virtual/heldRows.ts`) and moves the range as the
reader nears its ends or jumps outside it. Its handle takes indices of the
whole list. Only held rows have scroll offsets.

- Keep this layer surface-agnostic. Surface-specific paging, restore, grouping,
  and scroll intent stay with the consumer. Imports flow from surfaces to this
  adapter, never back into chat or review.
- The adapter never writes `scrollTop` or calls `scrollBy` directly (enforced
  by `scrollContracts.static.test.ts`). Both virtualizers take one required
  `scrollHost: VirtualizerScrollHost` (`utils/virtual/types.ts`), whose
  `applyScrollTarget` places index targets and `onCompensation` handles
  layout shifts.
- Controller-backed surfaces use `stick.attach(scroller, 'virtualizer')` and
  pass `stick.virtualizerHost`. The adapter connects write readbacks and
  geometry for the lifetime of each list. A surface can override
  `followsBottom` for its bottom-follow policy. Static lists choose the offset,
  reading row or reading row with a pinned start in
  `standaloneScrollHost` (`utils/scroll/list.ts`). Standalone lists open at
  the actual scroller offset on their first sized box. Pass `shown` to
  `LongListVirtualizer` for compact screens that cover a mounted list.
  Controller-backed lists seed the tail until a scroll event, a reading
  placement or an explicit viewport check supplies the position. A bottom
  pin can land before the spacer reaches its full height, so it keeps
  seeding the tail.
  `getScrollOffset()` reports the newest list measurement or controller
  observation. The list keeps its pre-clamp position for shift accounting.
  Follow steps (`kind === 'follow'`) preserve queued corrections. A placement
  clears them and the old reading point. For a relative destination use the
  callback form of `ScrollDestination` so the owner restores the range
  before measuring.
- The reading anchor tracks content at the viewport top. Keep it
  enabled unless the consumer already owns bottom-follow positioning. Mark
  containers that reuse descendant DOM nodes across distinct content items with
  `data-reading-anchor-unstable` (`READING_ANCHOR_UNSTABLE_ATTR`) so sampling
  rejects hits inside them. Mark a stable host that replaces its entire
  contents, such as a diagram, with `data-reading-anchor-reflow`.
- Use `scrollToIndex` to follow a row by key. On a long list use
  `scrollToStart` for a sort that should stay at zero across prepends.
  For a keyboard handoff await `scrollToRowForFocus`, then check the
  request and focus owner before calling `focus({ preventScroll: true })`.
- Resolve a pending jump's key on each measurement pass. Stop if the
  viewport moved independently or `readerInputRevision` changed. Check
  before slicing `held` for a deferred jump in `LongListVirtualizer`.
  Starting to read and choosing a reading anchor both advance the revision
  even when the scroll offset stays the same.
- Handle reads in index space answer for the `data` the caller last passed:
  each first applies a change not yet rendered, since frame owners sharing
  one native frame read between a change and its flush. Code that computes
  `data` reads only the rows the engine already holds through `heldHeight`,
  `heldPosition`, `measuredSize` and `keyAt`. An index read there would
  read its own result.

Read [`frontend-scroll.md`](../../../../../docs/architecture/frontend-scroll.md)
before changing measurement, compensation, anchoring, or write ownership.
