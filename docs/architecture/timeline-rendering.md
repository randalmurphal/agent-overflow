# Rendering timeline rows

Use this guide for transcript content and its layout. See
[Timeline viewport](timeline-viewport.md) for history and restore,
[Virtual lists](virtual-lists.md) for mounted ranges and
[Scroll motion](scroll-motion.md) for movement of the viewport.
Paths below start in `frontend/src/lib/`.

## Row identity and lifetime

A transcript item, a grouped row and its mounted component have different
lifetimes. Keep the order of the underlying records. A row can leave the
mounted window without its item leaving history.

- `timelineRowProjection.svelte.ts` constructs the structure that the
  list sees. Resolve live content from the current item by ID. A change
  to the text need not rebuild the group or project a new range.
- Keep the same key and shell through streaming, confirmation and
  settlement. Reserve space for controls inside the row. A later event
  has its own position in history. A render completing is not a new event.
- Use the pane's row UI state for expansion and other choices that
  survive remounts. Load a heavy payload only when needed. A mounted
  row leases the expansion it reads. Release on replacement or unmount.
  Do not store a mounted component or DOM reference in the pane cache.
- `threadRowUiState.svelte.ts` separates reuse from lifetime. Pruning
  removes the entry from reuse. A leased entry still receives its
  payload updates until the last release, even if a new entry has the
  same key. Clearing the pane also clears the item and payload indexes
  so a thread switch cannot route new data into an outgoing row.

`timelineRowUiRetention.ts` protects the reading range, the tail,
active items and their groups. A prune can skip the walk only when all
inputs, including active membership and the reveal boundary, are
unchanged. [Activity runs](activity-runs.md) own their member window
and collapse state. Opening a run can change both its inner range and
the height of a single outer row.

## Size priors

A prior is a measured height from another mount. It can improve the
first estimate. Only measurement of the current row establishes its
actual height. Restoring scroll intent and replaying measurements are
separate operations. Surfaces showing the same thread can share row
measurements while keeping independent reading positions.

### Reuse a height

`components/chat/timelineSizePriors.svelte.ts` selects an estimate on
the thread edge. The first row lookup chooses a bucket once for that
mount.

1. Match the rounded **content-box** width reported by
   `observeScrollSurfaceContentWidth` and the display settings in
   `typographySignature`. These include typefaces, font scale, the chat
   column limit and diff display choices. Do not mix in a synchronous
   border-box or client-width read.
2. Before the first width report, zero means unknown. Use the most
   recently captured bucket as a provisional estimate, even if settings
   changed. Correct it during [warm-up](timeline-viewport.md#warm-up-and-restore).
3. Require the pane's expansion signature to match. Within the bucket,
   look up each row by `nodeSignature` in `utils/timelineStructureSignature.ts`.
   For a leaf, sign the current item, including the summary length for
   in-place appends. A collapsed activity run shares the single-line
   header measurement. An open run depends on its members and mounted
   span. A mount-local run ID cannot identify that shape on return.
4. A miss falls back to an estimate from the row structure, then the
   kind table, then the default. Choose conservative estimates. A first
   measurement that shrinks the range can clamp a reader at the end
   before a correction is possible.

### Capture and release

Associate each size report with the content and layout at measurement.
On capture, walk the revealed rows. Prefer current mounted sizes, then
a matching observation, then a matching measurement carried from the
previous bucket. This keeps offscreen rows useful without pairing their
old size with edited text. Replace that geometry's bucket with the
result. Discard obsolete row signatures. An empty capture leaves the
previous bucket available.

Save position during travel without copying row sizes. Capture on
warm-up and in [quiet work](timeline-viewport.md#quiet-work), skipping
unchanged totals. On switch or unmount, capture even when the total is
unchanged. Two different rows can grow and shrink by the same amount.

`utils/virtual/priors.ts` bounds memory to 12 recent threads and three
geometries per thread. `priorsStorage.ts` keeps up to 50 threads in
versioned local storage. Writes coalesce by thread and flush on hide.
Evicting an in-memory entry allows later hydration. Explicit deletion
invalidates both stores. A missing, corrupt or unavailable cache must
leave ordinary estimation usable.

## Markdown and media

The [Markdown guide](../../frontend/src/lib/markdown/AGENTS.md) defines
the parser, renderer and host boundary. Keep a single owner of each
streaming text node. When changing from a literal to parsed content,
transfer the visible prefix without an intervening deletion, duplicate
or reordering. Test mutations within a delivery as well as the text
after it.

Async resources register through placement or failure. Release on
withdrawal as well. A settled signal can reveal the timeline, so a
module import finishing is insufficient. A rendered diagram or formula
records its height against the source that actually produced it. Wait
for a positive height if the surface has no layout yet.

- Mermaid serializes configuration and drawing. A pending replacement
  can keep the previous diagram visible. A detached render may finish
  filling the SVG cache but cannot replace a newer result or retain the
  old row through its mount registration.
- `utils/mediaBlobCache.ts` shares an in-flight fetch and makes a
  completed result available synchronously. Keep the displayed URL
  valid until the last holder releases it. Account for compressed bytes
  and decoded images separately.
- Reserve known image proportions before bytes arrive. Start a
  single-variant image or a remembered display tier at mount. A full-size
  viewer fetching bytes does not choose the inline display tier.
- `stores/imageTiers.ts` records width during resize delivery and
  publishes changed widths together on the next frame. Swapping a chip
  for an image inside the delivery can resize a shallower observed row
  too late for measurement in that frame. With no remembered tier this
  can leave the chip visible for one frame even with cached bytes.
  Keep observing derivatives for width and pixel-ratio upgrades. Release
  the subscription when no upgrade is possible or the source changes.

`AssistantMessage.svelte` measures the natural height of streaming
Markdown inside the message wrapper. A closing delimiter can unwrap a
line before more text arrives. Hold a dip of at most 48 CSS pixels for
up to 350 ms at the same width. Release larger dips on the next frame.
Reset on reflow, a deliberate wrap or disclosure change, and settlement.
This temporary minimum belongs to the live message. Never replay it as
a floor on a remounted history row.

## Composer and row layout

`ChatView.svelte` overlays the composer. Its measured height becomes
bottom padding on the scroll surface. Publish `--composer-height` before
notifying the controller of `composer-geometry`. The row wrapper fixes
the inherited value at zero so a change need not restyle every row.
Keep the keyboard edge and the entire chat column aligned during an
Android keyboard pull.

A direct send reserves the submitted draft's height while the new draft
can grow independently. With motion enabled, keep the space until the
incoming row has layout. Releasing against an estimate can clamp the
viewport backwards. Instant placement needs the final padding on
confirmation. The compact activity strip can release unused clearance
during a reveal when the next frame has enough remaining travel.
Desktop keeps a row of clearance. See `composerClearance.ts` and
`releaseAfterRowLayout`.

Disable browser anchoring on the scroller and spacer. Keep the
`will-change: scroll-position` hint on `.pane-scroll-surface` stable.
Promoting a mounted row as motion begins can force it to rasterize
again. An overlay scrollbar leaves the wrap width unchanged.

Contain vertical margins in `[data-row-geometry-content]` so the row's measured box
covers the visible content. Keep the scroll fade outside the moving
rows. Desktop transport banners overlay the column. Compact reserves
a row for an active banner to keep Back reachable.

## Motion inside a row

Keep settled text stationary relative to its row. The controller moves
the viewport. `TailClampedText` can slide the live line within a clipped
preview. `tailSlide.ts` bounds recovery after a long frame by the reveal
clock and the retained text. Keep enough lines for the maximum pending
slide when trimming the live tail.

Avoid transitions, row entry animations and transforms on transcript
content. Put an explicit jump's landing flash on the wrapper outside the
scroller. Ambient status indicators can use the shared stepped phases.
Stop live-only work when the row settles. The animation checks cover
chat components and shared styles. Inspect shared controls and renderer
output too when changing a row's subtree.

## WebKit backing surfaces

`timelineTiling.svelte.ts` gives short, active WebKit timelines a wide
backing surface behind a clip. Rows still use the viewport's width.
Crossing the tiling threshold reduces replacement of whole backing
surfaces on append. Apply the width change on a frame outside resize
delivery and release it after the live tail drains or the list grows
past the limit.

Check wrapping, horizontal travel and idle release as well as layer
allocations. Fewer replaced pixels can coexist with a higher peak in
resident surface memory. Use [native measurements](frontend-scroll.md#diagnostics)
for a claim about the displayed layer.
