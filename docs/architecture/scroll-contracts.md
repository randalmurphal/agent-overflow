# Scroll behavior

Use these stable references when changing a scroller or checking a regression.
[Frontend scrolling](frontend-scroll.md) maps each operation to its owner and
the tests that exercise it.

## Intent

- **C1.** A following view tracks new content. Start the correction when the
  geometry arrives. Live output can glide to the end. Restoration, reduced
  motion and reflow can require an immediate placement.
- **C2.** Upward input on a scrollable surface stops follow before same-frame
  growth can pin it. This includes fractional wheel input that produces no
  travel, touch and navigation keys. Grabbing the scrollbar or pressing the
  middle button takes control. Preserve a selection during a drag.
- **C3.** While reading, preserve the reading position through growth, shrink,
  reflow, paging and composer changes. A coordinate correction or an unavoidable
  range clamp never authorizes a jump to the end.
- **C4.** Resume on an explicit bottom jump or a reader's arrival. A gesture
  requesting more than 4 px, or a scrollbar drag, may land within 4 px of the
  end. Smaller gestures must reach the clamp. A downward request at the clamp
  works even without a scroll event. A rebound must account for upward input
  still in flight.
- **C5.** Remember the end the reader could see at input time. Downward travel
  can reach the current bottom during the 250 ms input window even with
  acceleration. A delayed landing or a landing at the earlier end needs travel
  attributable to the gesture. Coordinate shifts translate that end without
  spending the gesture. Upward input cancels the pending arrival.
- **C6.** Geometry, a programmatic write, an elastic overscroll or an
  unattributed change in `scrollTop` cannot establish reader intent. If
  travel reaches the browser before its input event, yield until classified.
- **C7.** Control-wheel zoom and `scrollend` cannot change intent. A nested
  scroller with room owns its gesture, including elastic movement at the edge.
  If travel chains to the outer scroller, or a fresh gesture starts at the
  inner limit, the outer scroller can take it.
- **C8.** After follow resumes, later chunks keep following without a second
  jump, including after a quiet interval.

## Placement and correction

- **C9.** Preserve native travel and momentum through a concurrent app write.
  Only an explicit takeover or an authorized restore may replace the position.
  With no input or clamp, follow the sampled path on the browser's grid.
  Account for [Safari page zoom](scroll-motion.md#browser-zoom) when comparing
  native and DOM readings.
- **C10.** One controller coordinates the glide and the list's corrections.
  Preserve the row through a head splice. A late measurement must neither
  cancel a live glide nor start a second one. Brief gaps between replies do
  not transfer control.
- **C11.** A settled bottom stays there through stale anchor corrections.
  A jump to the end or a drag to the end shows the actual last line, even
  with independently rounded dimensions and smooth CSS scrolling.

## Switch and restore

- **C12.** One restore owns the initial landing. Reader input, a new
  destination or a new session supersedes it. A late answer cannot reclaim
  the viewport. After placement, normal geometry rules apply.
- **C13.** On return, load and place the saved item when necessary. A
  following thread returns at the end. Reuse measured sizes only for matching
  content, geometry and expansion state, including explicit collapse.
- **C14.** Hide cold measurement corrections while the first rows settle.
  Wait for the current surface's evidence. A renderer finishing can shorten
  the wait only when layout is stable. A slow initial read gets its own
  measurement period.
- **C15.** Opening a streaming thread restores its history without playing
  the backlog as a live append.

## Streaming motion

- **C16.** During growth a following glide never reverses away from the
  end. Follow continuously across chunks and refresh rates with bounded
  catch-up after stalls. Replacing an estimate with a measurement must
  not add apparent travel. If a shrink clamps the view and the range
  returns to its parked target, recover in the same frame. Keep mounted
  rows stable at settlement.
- **C17.** Absorb small corrections during a glide. Settle large collapses
  and width reflow immediately. Real growth after a pause can glide again.
  Honor reduced motion.

## Row geometry

- **C18.** Contain vertical margins inside the measured row. The first
  Markdown child starts flush with its container.
- **C19.** Reserve space in the content that needs it. Keep fractional
  heights through a transient short remount. Release a reservation on
  completion or a deliberate size change. A streaming message can hold
  a small dip briefly at a fixed width. A real contraction must be able
  to shrink, and settled history needs no per-row minimum.
- **C20.** Use one content-box width signal for row-size reuse. Polling a
  second width or switching box models must not create an idle resize loop.
- **C21.** A collapsed reasoning tail keeps the newest glyph visible across
  a width-only rewrap.
- **C22.** At the bottom, fractional geometry oscillation cannot sustain a
  write loop. A real line of growth still moves the view.

## Hosts and history

- **C23.** An idle following view accounts for composer growth in the same
  frame. During live output, a change in the space available to the timeline
  must allow an active glide to continue.
- **C24.** Keep the jump button outside the scroller. Show it while reading
  or when a following window has newer pages. Hide it during restoration and
  on empty drafts.
- **C25.** Disable browser anchoring on the managed timeline. Its scrollbar
  takes no layout width. Desktop transport warnings overlay the view. Compact
  warnings leave navigation reachable. Resize and temporary cover preserve
  the reader's place.
- **C26.** Paging stays responsive and respects both edge gates. Do not loop
  on missing, busy or exhausted cursors. Keep the visible anchor or decline a
  cut. In history, ordinary disclosures hold the control and activity-run
  toggles hold the lower edge. Release each layout pause when its work ends.
  Reader input takes precedence.
- **C27.** Keep items ordered by `turnIndex` then `itemIndex` through late
  arrivals. Equal positions keep arrival order. An item id identifies the
  anchor when positions coincide.
