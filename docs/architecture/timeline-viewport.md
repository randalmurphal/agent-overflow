# Timeline viewport

`MessageTimeline.svelte` connects the thread's loaded history to a
[virtual list](virtual-lists.md) and one [scroll controller](scroll-motion.md).
The store decides which items are available. The list knows where they
are. The controller decides whether to follow, restore or leave the
reader in control. Distinguish a change in loaded history, a change in
[rendered rows](timeline-rendering.md) and a change in measured height.
Any one can occur without the other two.

## Thread switch

Save the outgoing position as the end or an item ID and its viewport
offset. An index is local to one projection. The same item can be in
another page or inside a group on return.

- `threadSwitchLoad.svelte.ts` snapshots the outgoing window on switch
  and on close, including replacement by a draft. Skip deleted threads.
  A same-thread reload has a new generation and must verify its own data.
- Stage a bounded in-memory or durable window and verify it with
  `SyncThreadWindow` before mounting those rows. A fresh answer can keep
  the window. A missing or stale window needs a page. See
  [thread replica sync](thread-replica-sync.md).
- `timelineRestore.svelte.ts` starts restore before the list can publish
  the incoming estimates. A verified draft has no history to restore.
  Place the end against the revealed rows, or load the saved item, resolve
  it in the current grouping and place its row at the saved offset. If
  the item is gone, restore the end. A failed load must still surface
  its error.
- Check the navigation and switch identity across waits. A new jump,
  switch or reader gesture can withdraw the landing. A superseded load
  cannot fall back to the end. A reader who moves during an explicit
  jump also owns the resulting position.

## Jumping to an item

`timelineRestore.svelte.ts` owns the landing. For an item outside the
loaded window, `loadUntilItem` claims both paging edges. Pass the
navigation's liveness check through the lookup and any run-member read.
`releaseEndedNavigation` frees the edges on cancellation. A late reply
cannot install its slice or release a newer claim.

Resolve the item against the current groups. Opening an activity run
can change the row index, so resolve again after the flush. Claim the
view at the write. An unrelated layout hold can finish while a jump is
loading, and the landing ends any remaining hold. The `timeline.jump`
trace distinguishes an absent item from a loaded item the renderer
cannot resolve. A row still held by the reveal gate can land at the
last revealed row.

## Warm-up and restore

Hide the first measurement corrections while a nonempty timeline restores.
A slow fetch can outlast the empty list's warm-up. Arm again just before
the first verified rows mount, even on a cache hit. An empty result needs
no second wait. Ordinary pages, streaming appends and rows released by
the reveal gate update the visible list in place.

`utils/scroll/observers.ts` keeps the deadline on the surface. Replacing
the measurement source discards its samples and quiet timer. The current
source must report geometry before an early reveal.

1. Chat also needs a Markdown settlement since arming, or no mounted
   Markdown. Mounting the first block withdraws the absence signal.
   `Streamdown` reports after pending resources release and their result
   or fallback reaches the DOM. A cancelled renderer must release its
   registration without publishing a stale result.
2. With that evidence, reveal immediately if every mounted row has a
   measurement and the largest first correction is at most 8 CSS pixels.
   [Size priors](timeline-rendering.md#size-priors) can make this possible
   on a return.
3. Otherwise wait for quiet. The full interval is 100 ms. A small
   nonzero height correction with settled content can shorten it to
   16 ms. Width-only samples keep the interval selected by the last
   height change. Withdrawing settlement disarms the quiet timer.
   The 2.5 s deadline bounds the wait even during continuous output.

Use `warmReason` and the first geometry samples to distinguish early
settlement from the deadline. A visible result alone cannot tell which
path ran.

## Live content

### Stream activity

`lastLiveContentAt` records when output advanced on that surface. Count
changes to prose, reasoning, tool previews and results, including a real
status change. Repeating the same status does not renew activity. Child
transcripts and background task output have their own clocks. An activity
run at the tail reads the pane clock. Leave a snapshot unstamped. Zero
is a valid time.

The controller treats an advance as live for 500 ms. This can retire
cold-load settling and keep an arriving glide ready for more output.
After quiet, the glide verifies its final position and releases the
frame callback. Later growth can start another glide regardless of the
time since the last append.

### Structural appends

`threadPaneScroll.svelte.ts` marks a structural append and stamps activity
before the list flush. Call `markLiveAppend` when an admitted item enters
the window, withheld rows become visible, or a confirmed queued message
moves out of its preview into the transcript. This includes a sent
message and an edit-and-resend replacement. A pane showing older history
can receive an event without admitting the item. Initial loading belongs
to restore.

The mark lasts up to 250 ms. A row can join an existing group without
changing height. A head removal can also absorb all the new height while
leaving the follower short of the end. Resolve [the committed correction](scroll-motion.md#resolve-geometry-after-layout)
and any later measurements through the controller. The pane need not
schedule a second read.

## Paging

`timelinePaging.ts` probes the edges on reader travel, including overlay
drags. An upward gesture can request older history even at the top clamp.
When the prefetch zones overlap, require upward intent for older history
and defer automatic newer paging. A spring step, navigation placement
or layout correction can update the range and saved position without
requesting a page.

Each edge has two independent checks.

- The timeline's auto-load gate waits for another reader gesture or
  a cooldown after a completed request. A response refused because its
  edge moved does not consume the gate.
- The store tracks progress using the full cursor, including the item
  index within a turn. A failure or a page that leaves the cursor where
  it started stalls automatic requests at that edge. Explicit loads
  can retry. Cursor progress, a replacement window or a revert clears
  the corresponding block.

A short window can contain many items folded into a few runs. Once
the visible list is measured, quiet work can load one page at a time,
older first, until it covers both prefetch zones or reaches the retention
target. Skip stalled edges and zero-height viewports. See
[page composition and run members](timeline-window-pages.md).

## Live window bounds

`threadTimelineWindow.svelte.ts` keeps a bounded range in the active
scope. A main transcript holds top-level items. A child transcript
holds that agent's direct children. The launch row's aggregate can
change without retaining every child in the parent.

`keepWindowNearReader` protects the visible range, including members of
visible groups and collapsed runs. After an older or newer load, favor
the newly fetched edge. Keep the tail for a follower. During a stream,
center the buffer on a reader in history and offer a way back to the
newer edge. Preserve the run information needed at each cut and make
dropped edges loadable again. Defer a cut that cannot protect the
visible rows, even above the hard ceiling.

A mounted pane can defer trimming until visual quiet. The provider can
finish before the reveal smoother or glide does. The hard ceiling ends
the streaming deferral. A pane without a mounted timeline can trim
directly at settle. Correct placement under a cut still depends on
[keyed list reconciliation](virtual-lists.md#data-geometry-and-rendering).

## Reconnect

Keep the painted extent while verifying a warm window. If sync returns
a page, `threadRetainedTimelineRefresh` assembles the retained extent
offscreen and refreshes explicitly loaded run members before replacing
it. A byte-limited initial page alone can be shorter than the viewport.
Reuse only freshly read rows in a replacement. A multi-read result needs
verification against its own digest on the next sync.

`stores/timelineCatchup.ts` coalesces transport recovery (`transportRecovery`)
and foreground return (`visibilitychange`, `resume`, persisted `pageshow`,
and native `lease: active`) into one per-backend catch-up epoch. While an
epoch is open, events flushed for that backend snap received text instead
of replaying background backlog through the smoother, and a surviving open
socket fences its prefix behind an ordered tagged `ping` echo before
settling.

`timelineReconnect.ts` listens to the backend serving this thread.
Pause per-delivery follow for a follower without transferring ownership
(`stick.owner === 'following'`, so refreshes and window cuts still keep
the tail). On settle, drain the received text once, let the DOM update,
revalidate and measure mounted rows, then land once. A switch or cancelled
recovery withdraws the work.

Catch up once only if the same elements still follow, reader input and
escape revisions are unchanged, and width is stable within a pixel.
`resolveReconnectCatchup` requires content growth or a structural/chase
change and a gap beyond arrival tolerance. Glide only when the measured
distance is at most `min(160px, 25% of usable viewport)`; snap for more or
for reduced motion while holding `beginContentReconciliation` through the
newly mounted tail's row measurements. A reader in history keeps their
place.

## Run height changes

`timelineWindowAnchor.svelte.ts` handles changes to the outer timeline.
The [activity run](activity-runs.md) owns its inner clip.

- On a reader toggle, keep a follower at the new end. In history, keep
  the last visible row at its distance from the bottom. Expansion uses
  the space above it first.
- Release automatically opened runs during quiet work. Follow yields
  to an active or armed glide. In history, ordinary relative corrections
  account for offscreen changes.
- An explicit reveal chooses its own destination when it expands a run.

A toggle can pause automatic writes through the DOM flush and a fresh
measurement of the affected rows. A history install uses
`timelineReconciliation.svelte.ts` to hold through the new window.
Release either hold when the
[measurement wait](virtual-lists.md#measuring-and-publishing) ends.

## Quiet work

`timelineQuietWork.ts` coalesces structural triggers and scroll ends.
Test the current controller state when the callback runs. Defer expensive
work while a glide is running or armed and while the reader is scrolling.
A timed recheck can retry work but cannot end a gesture.

The passes in `MessageTimeline.svelte` retry trimming, fill a short
viewport, release opened activity runs, prune row UI state and save
measurements. Row UI pruning can also run during streaming because it
leaves mounted geometry alone. Allow at most one geometry-changing pass
per callback. Report a change only when geometry really changed, so the
next pass can use fresh measurements and the queue can become idle.
