# Scroll motion

Use this guide when changing who may move a viewport, how an input is
attributed or how a correction reaches the screen. The [behavior
contracts](scroll-contracts.md) describe the expected results. Paths here
refer to [`frontend/src/lib/utils/scroll/`](../../frontend/src/lib/utils/scroll/).

## Choose the operation

A controlled scroller has one owner in `intent.ts`. `restoring` reserves
the first landing, `following` permits automatic motion and `reading`
preserves the reader's place. The controller in `index.svelte.ts` exposes
that same value to the template. A pause temporarily blocks follow writes
and leaves ownership intact.

| Request | Operation |
|---|---|
| Open at the end or take the reader to the latest message | `jumpToBottom`. If the last item is outside the held range, supply the list and its last index so it can mount that end first. |
| Follow a replacement still acquiring its tail | `followReplacement` |
| Start reading in place or move to a row or position | `stopFollowing` or `readAt`. Starting to read advances the input revision even at the current position. |
| Keep an existing follower at the end through layout | `repinBottom`. Supply the source for a virtual end so automatic work can respect an active glide. |
| Report a host geometry change | `observe` with the corresponding cause. Content measurement already has its own delivery path. |
| Keep a control stable through a disclosure | `preserveScrollAnchor`. For a longer layout transaction, release `pauseAutoScroll` on every exit. |

For a list without follow, use its [standalone host](virtual-lists.md).
All overlay scrollbars use their surface's control. Keep the same writer
from capture to release, even if a live activity run becomes historical.

## Attribute input before deciding to follow

The input handler can run before the browser moves, between two pieces of
movement or after the new position is already readable. An upward request
can stop follow without moving a pixel. Conversely, focus, layout and a
browser clamp can all move the view without a request. `UnclaimedTravel`
in `readerInput.ts` makes a following surface yield to unexplained upward
movement. If no input claims it, reconsider the current target when the
gesture session ends.

- Register scrollable transcript bodies with `nestedScroll`. The walk in
  `wheelAttribution.ts` checks registered elements up to this scroller.
  Avoid measuring styles on each wheel event. Keep native chaining enabled.
  The inner box keeps a gesture through elastic overscroll. Actual travel
  in the outer scroller can transfer the gesture, as can fresh input at
  the inner limit. Count a descendant's scroll only at its own boundary.
- Use `navigationKeyScrollDelta` for keyboard input. A key consumed by
  the editor stays there. On macOS, unmodified Home, End, Page Up and
  Page Down can scroll even from an editor. Check whether the inner
  scroller can move first. A touch drag accumulates subpixel movement
  before choosing a direction.
- Selection under a held button suspends writes while the clock advances.
  Scrolling during selection gives the reader control.

For a downward landing, retain three separate values. The requested
distance sets the tolerance ([C4](scroll-contracts.md#intent)). The
outstanding travel determines whether a delayed scroll can still count.
The end visible at input time lets the reader catch up even if a row
grows before the event arrives. A coordinate correction translates that
end without paying down travel. A placement starts a fresh baseline.

Wheel and page inputs carry distance. An arrow or touch step can produce
one movement of unknown length. End can take several events. Upward
input, a shrink clamp or a new placement can invalidate an old landing.
The input window permits native acceleration. Keep that distinct from the
reader idle timer, which frees quiet work and pending shift accounting.

## Track the browser position

`resolver.ts` chooses a correction, a pin, a glide or no action.
`chokepoint.ts` checks the live permission to write. `ledger.ts` tracks
the resulting position and asks `grid.ts` to move the element. A decision
to pin can still yield to a reader whose movement became visible after
the decision.

- A **placement** establishes the next baseline. A list target moves
  relatively. An explicit takeover, such as a scrollbar grab, can replace
  pending travel.
- A **coordinate shift** translates the reader's place as content moves.
  Carry the unsent fraction. Until the browser acknowledges the shift,
  use the same decoder for partial or combined movement in a scroll event
  and in a synchronous position read. Do not count an echo as input.
- A **range clamp** can happen between the first measurement and the
  write. `ScrollShiftMark` captures that earlier position and clamp history.
  Subtract only the clamp since the mark. A displacement measured after
  layout already includes it. Keep elastic overscroll out of reader
  travel, and keep the actual readback of a saturated end.
- A list can measure before the controller receives the corresponding
  scroll event. `positionRevision()` distinguishes the accepted positions
  either side of that measurement, including a newer acceptance at the
  same offset.

## Native travel during layout

Even a relative write can stop an in-flight wheel or key animation in
WebKit. `layout.ts` protects motion from input through native completion,
including a resize before the first scroll. Instead of writing during
the gesture, move the content origin by the opposite of the correction.
Adding 200 px above the reader can use a −200 px top margin. If the
reader scrolls up 20 px, releasing the margin and applying the correction
together leaves `scrollTop` 180 px higher and the line 20 px lower.

A matching `scrollend` releases the margin. An older write's end can
arrive while a new gesture still awaits movement. A pause in event delivery
does not show that the gesture ended. A margin can remain until the next
gesture ends, a range boundary, explicit navigation or detach. The
scrollbar represents the range the reader can use during that time.

Near the start, restore the full range within one viewport once outstanding
upward pixel-wheel travel has landed. Include overlapping steps. A placement,
a clamp and movement from before the step do not spend it. A line-mode wheel
or relative key can restore at the edge or on native completion. Home
targets the start of the loaded range. During that animation leave the
absolute position to the browser. Settle before measuring a new destination.

The [list adapter](virtual-lists.md), activity clips and the review
conversation use this layout owner. An activity clip records positions
even before paging is armed.

## Resolve geometry after layout

An ordinary controller watches content and viewport together in
`observers.ts`. A virtual list publishes after committing the range and
correction. Publish a shift even if the total height stayed the same.
For example, removing one row at the head and appending one of equal
height can leave a follower one row short. A repeated geometry sample
needed only by follow must not wake paging or the navigation rail.

A leading splice keeps the reading point. A remeasurement above a warm
follower may redirect to the end when the correction would move it away,
the view is already close or the glide is idle, and no structural append
is awaiting motion. If reader travel prevents that pin, apply the layout
correction. Rebase the glide at the actual landing.

A warm follower normally glides on growth. A pending structural append
can also start a glide when the end is ahead after a shift or shrink.
Without a mark, a same-height correction can repin an idle follower.
A running glide absorbs small corrections. Width reflow, cold measurement,
a pinned remeasurement and [history reconciliation](timeline-viewport.md#run-height-changes)
can require immediate placement. Neither an expired append mark nor
live activity can release a measurement hold.

## Motion and scheduling

`motion.ts` integrates position and velocity in CSS pixels over elapsed
time. Preserve fractional progress through a repeated position and rebase
when content moves. `spring.ts` owns the chase token, retargeting, arrival
and cancellation. A callback for a retired token must leave the current
glide untouched. Recheck the live range at arrival. Accept a rounded
landing within the measured tolerance and invalidate it when the target
moves away. A shrink followed by regrowth permits an immediate correction
back to the parked target only with evidence of a browser clamp.

The shared `animationFrameBatcher.ts` runs spring steps in
`before-dom-update`, against the last published geometry. Text reveal
and rail updates run in `dom-update`. Work requested inside a dispatch
belongs to the next frame. Cancel only the callback owned by the retiring
surface. Preserve this ordering in a multi-pane trace before changing it.

Cadence measurements describe motion. They do not select the velocity.
A long interruption or a recent visibility resume can justify skipping a
backlog more than one viewport deep. Distance alone is insufficient.
Reduced motion and low power land immediately, including when enabled
during a chase. Transport catch-up has a [separate boundary](timeline-viewport.md#reconnect).

## Browser zoom

`grid.ts` measures accepted steps and write intervals on a private
scroller. Calibration never moves the reader's view. Cache the result
per document and recheck the scale after a resize or zoom change.
Device pixel ratio alone cannot predict the grid.
`position.ts` samples the continuous path on that grid. A flooring DOM and
a native layer rounding the delta can disagree even at unit zoom. Send
the integer displacement both accept when calibration identifies that
grid. For truncated WebKit readbacks below 100%, recover the step that
produced the integer, including float32 rounding at large offsets, and
choose a request just inside the destination interval.

Live follow, corrections and list navigation use instant relative
`scrollBy` at every scale to preserve concurrent input. At non-default
browser page zoom Safari can add the unscaled delta to its native layer.
The display can drift from correct DOM positions. Jump to latest or
grab the scrollbar to realign it. The desktop webview keeps 100% page
zoom when Interface Scale changes the root font size.

An explicit takeover uses instant `scrollTo`. At the reported end, let
the browser saturate the request. Subtracting two separately rounded
dimensions can stop a pixel short. A linked file also places the viewer
absolutely on both axes. The [native check](frontend-scroll.md#diagnostics)
distinguishes DOM coordinates from the scrolling layer.
