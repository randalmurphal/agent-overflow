# components/virtual/

These components bind the windowing engine to the DOM. Keep grouping,
paging and the choice of a reading position in the calling surface.
Imports flow from surfaces into this adapter.

- Choose a list and its `VirtualizerScrollHost` together. Use the
  [range and host guide](../../../../../docs/architecture/virtual-lists.md#choose-the-range-and-host)
  for follow, standalone lists, long ranges and covered panes.
- `TimelineVirtualizer.svelte` measures and commits rows.
  `LongListVirtualizer.svelte` selects the part of a large list that
  fits. Preserve the [data and measurement order](../../../../../docs/architecture/virtual-lists.md#data-geometry-and-rendering)
  when changing either adapter or `utils/virtual/`.
- `listPosition.ts` works in scroller coordinates. Route every placement
  and correction through the host. Check [native travel](../../../../../docs/architecture/scroll-motion.md#native-travel-during-layout)
  before changing write order.
- For a [reading anchor](../../../../../docs/architecture/virtual-lists.md#reading-through-a-resize)
  or a [jump and focus handoff](../../../../../docs/architecture/virtual-lists.md#navigation-and-focus),
  use the list handle. A mounted row can leave the window during a wait.
