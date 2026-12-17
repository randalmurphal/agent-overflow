# components/virtual/

This directory adapts the surface-agnostic windowing engine in `utils/virtual/`
to the DOM. Chat and review surfaces share it.

`TimelineVirtualizer.svelte` owns scroller and row observation, spacer layout,
absolute row positioning, scroll-event input, and the
`TimelineVirtualizerHandle`. It delegates synthetic `scrollend` timing to
`utils/virtual/scrollEndSynthesis.ts` and multi-pass `scrollToIndex` to
`utils/virtual/indexScrollConvergence.ts`. `VirtualRow.svelte` mounts and measures one row.
`LongListVirtualizer.svelte` wraps it for lists that can pass a browser's
element height limit: it hands the virtualizer a contiguous range of rows
that fits (`utils/virtual/heldRows.ts`) and moves the range as the reader
nears its ends or jumps outside it. Its handle takes indices of the whole
list; only held rows have scroll offsets.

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
  `trackReadingAnchor` for its reading anchor policy. Static lists choose the offset,
  reading row or reading row with a pinned start in
  `standaloneScrollHost` (`utils/scroll/list.ts`). `getScrollOffset()` answers from
  `knownScrollTop()` when wired so silent ledger resyncs never lag consumer
  offset reads, while the internal mirror stays pre-clamp for shift accounting.
  Follow steps (`kind === 'follow'`) never discard a queued coordinate-frame
  compensation; explicit placements and reader moves do.
- The reading anchor tracks content at the viewport top. Keep it
  enabled unless the consumer already owns bottom-follow positioning. Mark
  containers that reuse descendant DOM nodes across distinct content items with
  `data-reading-anchor-unstable` (`READING_ANCHOR_UNSTABLE_ATTR`) so sampling
  rejects hits inside them. Mark a stable host that replaces its entire
  contents, such as a diagram, with `data-reading-anchor-reflow`.
- A pending `scrollToIndex` may converge through later measurement passes only
  while the viewport remains where that journey last placed it and
  `readerInputRevision` is unchanged. Cancel immediately on reader input or
  unrelated motion rather than overriding the reader (including before slicing
  `held` on deferred off-range jumps in `LongListVirtualizer`). It follows its
  destination row by key across data changes; an index is only a per-pass cache.
- Handle reads in index space answer for the `data` the caller last passed:
  each first applies a change not yet rendered, since frame owners sharing
  one native frame read between a change and its flush. Code that computes
  `data` uses only the keyed reads (`measuredSizes`, `keyAt`), which apply
  nothing; an index read there would read its own result.

Read [`frontend-scroll.md`](../../../../../docs/architecture/frontend-scroll.md)
before changing measurement, compensation, anchoring, or write ownership.
