# Frontend scrolling

A pane can be following the end or reading a specific line. Preserve that
choice across layout, delivery and navigation. Start with the affected
[observable behavior](scroll-contracts.md) and identify the element that
actually scrolls. A single pane can have several.

## Where to make a change

| Change | Owner |
|---|---|
| Input, bottom follow, glides, coordinate corrections, scrollbar writes or browser zoom | [Scroll motion](scroll-motion.md) and `frontend/src/lib/utils/scroll/` |
| Row sizes, the mounted range, long lists, focus or jumps by key | [Virtual lists](virtual-lists.md), `utils/virtual/` and `components/virtual/` |
| Thread switch, restore, paging, reconnect or quiet work | [Timeline viewport](timeline-viewport.md), `MessageTimeline.svelte` and its `timeline*` modules |
| Row identity, expansion, Markdown, media or measured sizes across remounts | [Rendering timeline rows](timeline-rendering.md) |
| Loaded history and the members of a large run | [Timeline window pages](timeline-window-pages.md) and [activity runs](activity-runs.md) |
| Searching offscreen content or selecting a pane's active region | [Pane Find](pane-find.md) |

### Choose a scroller

- **Following content.** `createUseStickToBottomController` owns one
  scroller. Chat, subagent clips and review CI logs attach its virtualizer
  host to the list. A live task tail uses an ordinary content box. The
  live activity run has its own controller inside the timeline.
- **A list without follow.** Use `standaloneScrollHost`. Choose whether
  to preserve the top row, the start, or a fixed offset when data moves.
  Connect the list and its overlay scrollbar to that same host.
- **A changing section in normal flow.** `createMeasuredScrollLayout`
  can keep a reading point stable during a gesture. The section chooses
  the point. `ReviewConversation.svelte` uses a card in the conversation.
  The [workflow map](workflow-run-map.md) has a different destination,
  the active step, and its own motion policy.
- **A local reveal.** `revealInParent` addresses the first scrolling
  ancestor, even when it has no vertical travel. A managed owner handles
  the request there. Otherwise the helper moves only that element.
  `focusInParent` also prevents focus from scrolling the pane strip.
  For a multi-level reveal, ask each owner explicitly, inside out.
  A linked file centers its line within the viewer and scrolls horizontally
  only enough to expose it.

### Budget for high refresh

At 165 to 244 Hz the entire frame takes about 4 to 6 ms, including style,
layout and paint. A scroll within the mounted range should do one accounting
pass on its scroller and leave the row projection alone. Avoid forcing
layout after writes. Count measurements, renders and retained nodes as well
as elapsed time. Compare an unchanged range with a boundary crossing and
a text edit with a structural change. Include the active pane beside a
second streaming pane.

## Diagnostics

Use the [frontend checks](../../frontend/AGENTS.md) and
[Playwright harness](../../e2e/AGENTS.md) for the affected callers.
Choose a check that observes the consequence of a wrong decision.

| Question | Useful check |
|---|---|
| Was movement attributed to the correct source? | Exercise the ledger, resolver and `scrollInterleavings.test.ts` with a partial echo, clamp or delayed input. |
| Did the same line stay visible? | In a browser test, track its id and viewport offset during the change and after release. Check the surrounding pane as well as the inner clip. |
| Did an edit do unnecessary work? | Measure projected rows, render counts and geometry publications in `timelineVirtualizer.browser.test.ts` and `longListVirtualizer.browser.test.ts`. |
| Did the app receive real travel? | Use the relevant `timeline-wheel`, `pane-keyboard-scroll`, `reader-stop-scroll` or `scroll-dpr` specs, including mobile WebKit where applicable. A synthetic wheel can test intent separately from travel. |
| Did the native view move as requested? | Compare the DOM and native presentation. Follow the [native test guidance](../specs/testing-harness.md#checking-native-scroll-behavior) for input ordering and the limits of that evidence. |

In a macOS login session, build `make netns-tool` in the repository root.
In `frontend/` run `../bin/ao-netns pnpm run check:native-scroll`.
The harness compares spring samples with direct placements, overlaps input
with a spring frame, prepend and index correction, and delays wheel delivery
across a resize. Its page zoom cases check explicit takeovers. Check
[relative motion under zoom](scroll-motion.md#browser-zoom) separately.
Use `make soak-contract` for the WebView2 compositor checks.

### Reading a trace

Use `UI_TRACE=1` for event timing. `DEBUG=1` also enables `UI_ORACLES`,
which adds observers and DOM walks. Separate those costs when
[measuring a hot path](agent-harness.md#choosing-a-performance-measurement).
Inspect `window.__agentOverflowUiTrace.dump()` or `.filePath()` in a trace build.

1. Establish the current owner with `scroll.escape.set`. For an opening
   thread, correlate `timeline.coldload` and `timeline.coldload.sync` with
   the paint source, prior hits, warm-up and any superseding switch.
2. Compare `scroll.contentRO` with `scroll.write` and `scroll.follow.yield`.
   The resolver can choose a pin that the writer then declines because
   input has moved the surface. Repeated tick writes are sampled.
3. Use `scroll.spring.ticks` for individual steps, `scroll.spring.chase`
   for a whole glide, and `scroll.writeRefusal` for an element that accepts
   calls without moving. Compare `frame.loaf` where supported. A repeated
   grid position can be normal at high refresh.
4. When position is stable but the text moves, compare the row and the
   text rectangles. Check `timeline.margin.diverge` for a vertical margin
   outside a measured box. If both rectangles are stable, inspect the
   native layer and displayed pixels.
