// Repro attempt for the reported "append after a quiet gap jumps instead of
// gliding" (2026-07-29, post-1e92c94a): a tool round-trip leaves the pane
// silent long enough for the liveness hold (500ms), the structural one-shot
// (250ms), and the spring sentinel to all lapse — then the next wire append
// lands. Reported shapes:
//
//   A. prose -> first tool call (a NEW activity run row appears),
//   B. thinking -> next bash INSIDE the live run (the screenshot case),
//   plus streaming variants that drive the REAL reveal machinery (per-item
//   smoother, reveal gate, completion patch) at wall-clock pacing, with a
//   composer-geometry observation landing beside the append the way the
//   ActivityRail's working-row resize does in the app.
//
// Test C is the boundary that actually reproduced the report: NO silence —
// the spring sits sentinel-idle under clamped thinking, the viewport regrows
// as the rail's working row leaves, and the appended row returns the target
// to the sentinel's entry value, which the stranded-oscillation recovery used
// to misread as a content restore and snap (fix: clientHeight-rebased
// sentinel entry, scroll/spring.ts).
//
// Appends go through pane.applyProviderItemUpserts — the real wire path, the
// one that arms the structural spring and stamps liveness — never the bare
// upsertItem the other suites use as a convenience.
//
// The assertion mirrors activityRunScroll.browser.test.ts's slide-glide
// contract: the opened bottom gap closes GRADUALLY (several intermediate
// samples), never in a single frame. On failure the scroll write-chokepoint
// trace (enabled per test; MODE === 'test' opens the build gate) is attached
// so the culprit write's caller tag is in the assertion message.
import { afterEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { tick } from 'svelte';
import { makeItem } from '../../../test/helpers/chat';
import { raf, waitFor } from '../../../test/helpers/browserFrames';
import {
  distanceToBottom,
  mountTimeline,
  seedTimelineItems,
  setupTimelineHarness,
  waitForQuietBottom,
  type QuietBottomOptions,
} from '../../../test/helpers/timelineBrowserHarness';
import {
  clearUiRenderTrace,
  getUiRenderTraceRecords,
  setUiRenderTraceEnabled,
} from '../../utils/uiRenderTrace';
import { LIVE_CONTENT_ACTIVE_HOLD_MS } from '../../utils/liveContentActivity';
import type { ThreadPane } from '../../stores/thread.svelte';
import type { Item } from '../../types/models';

setupTimelineHarness();

afterEach(() => {
  // Clear BEFORE disabling: setUiRenderTraceEnabled(false) force-flushes,
  // and the flush binding is not mocked in this suite.
  clearUiRenderTrace();
  setUiRenderTraceEnabled(false);
});

const QUIET_BOTTOM: QuietBottomOptions = { epsilonPx: 2, stableFrames: 12, frameBudget: 480 };
const DRIFT_PX = 1;
// Past LIVE_CONTENT_ACTIVE_HOLD_MS, the longest of the clocks (the
// structural one-shot is 250ms), with margin, so every clock has provably
// lapsed and the sentinel is dead.
const SILENT_GAP_MS = LIVE_CONTENT_ACTIVE_HOLD_MS + 300;

const PROSE = {
  question: (i: number) => `Question ${i}: does the fixture hold **enough** prose to wrap?`,
  replyLead: (i: number) =>
    `Reply ${i} carries a couple of sentences of ordinary prose so the row has a realistic height and the markdown pipeline is genuinely exercised.`,
  replyList: `- one point\n- another point\n- a third with \`inline code\``,
};

// Long enough to exceed the collapsed thinking clamp (3 lines), so the late
// drain produces NO outer-row growth — the real reason no chase (and no
// sentinel) exists when the tool call lands.
const THINKING_TEXT =
  'Measured_at timestamp advances, and while that is running I will grab an admin token and test the health endpoints. ' +
  'First I should check the compose configuration to confirm the app is running on port 8000. ' +
  'Sweep is live with 4 rows returned in 6ms and per-target retry fields null as expected. ' +
  'Now I will check the admin API health endpoints and verify the non-happy paths as well.';

function bash(id: string, turnIndex: number, threadId: string, status: Item['status'] = 'running'): Item {
  return makeItem({
    id,
    threadId,
    turnIndex,
    itemIndex: 0,
    kind: 'tool_call',
    toolName: 'Bash',
    status,
    summary: `Bash: PG=sample-project podman exec $PG psql -U postgres -d app (${id})`,
    createdAt: turnIndex,
    updatedAt: turnIndex,
  });
}

function thinkingItem(
  id: string,
  turnIndex: number,
  threadId: string,
  status: Item['status'],
  summary: string,
): Item {
  return makeItem({
    id,
    threadId,
    turnIndex,
    itemIndex: 0,
    kind: 'thinking',
    role: 'assistant',
    status,
    summary,
    createdAt: turnIndex,
    updatedAt: turnIndex,
  });
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/** Scroll-relevant trace records since `sinceSeq`, compact enough for an
 * assertion message. */
function scrollTraceSince(sinceSeq: number): string {
  return getUiRenderTraceRecords()
    .filter((r) => r.seq > sinceSeq && r.label.startsWith('scroll.'))
    .map((r) => {
      const d = r.data as Record<string, unknown>;
      const bits = [r.label];
      for (const key of ['caller', 'writeCaller', 'kind', 'delta', 'requested', 'beforeTop', 'afterTop', 'willSpring', 'willPin', 'startSpring', 'springActive']) {
        if (d && d[key] !== undefined) bits.push(`${key}=${String(d[key])}`);
      }
      return bits.join(' ');
    })
    .join('\n');
}

/**
 * Sample the bottom gap per frame until it closes (or the frame budget runs
 * out) and assert the closing motion was a glide: gradual, with intermediate
 * positions — not one write covering the whole distance. `sinceSeq` scopes
 * the trace dump attached to a failure.
 */
async function expectGlide(scrollEl: HTMLElement, opened: number, sinceSeq: number): Promise<void> {
  const gaps: number[] = [];
  for (let i = 0; i < 120 && (i === 0 || gaps[gaps.length - 1] > DRIFT_PX); i += 1) {
    await raf();
    gaps.push(distanceToBottom(scrollEl));
  }
  const detail = (): string =>
    `opened ${opened.toFixed(1)}px; samples: ${gaps.map((g) => g.toFixed(1)).join(', ')}\n--- scroll trace ---\n${scrollTraceSince(sinceSeq)}`;
  expect(gaps[gaps.length - 1], `gap must close\n${detail()}`).toBeLessThanOrEqual(DRIFT_PX);
  const partial = gaps.filter((gap) => gap > DRIFT_PX && gap < opened - DRIFT_PX);
  expect(
    partial.length,
    `glide must pass through intermediate positions, not snap\n${detail()}`,
  ).toBeGreaterThanOrEqual(2);
}

function lastTraceSeq(): number {
  const records = getUiRenderTraceRecords();
  return records.length ? records[records.length - 1].seq : 0;
}

/** Drive a thinking row through the real streaming machinery: streaming
 * upsert, wire deltas at `chunkMs` pacing, then the settle patch whose
 * summary re-asserts the received text (the Codex/Claude completion shape). */
async function streamThinking(
  pane: ThreadPane,
  threadId: string,
  id: string,
  turnIndex: number,
  opts: { chunks?: number; chunkMs?: number } = {},
): Promise<void> {
  const chunks = opts.chunks ?? 10;
  const chunkMs = opts.chunkMs ?? 60;
  pane.applyProviderItemUpserts([thinkingItem(id, turnIndex, threadId, 'streaming', '')]);
  await tick();
  const step = Math.ceil(THINKING_TEXT.length / chunks);
  for (let i = 0; i < chunks; i += 1) {
    const delta = THINKING_TEXT.slice(i * step, (i + 1) * step);
    if (!delta) break;
    pane.applyItemDelta({
      threadId,
      itemId: id,
      kind: 'thinking',
      delta,
      updatedAt: turnIndex + i + 1,
    });
    await sleep(chunkMs);
  }
  pane.applyItemPatch({
    threadId,
    itemId: id,
    kind: 'thinking',
    patch: { rev: 0, status: 'completed', summary: THINKING_TEXT, updatedAt: turnIndex + chunks + 1 },
  });
}

// In an open stream the smoother stays armed. Wrapped text can grow
// for many frames without changing the height of its current line.
async function waitForStreamingText(scrollEl: HTMLElement, itemId: string, text: string): Promise<void> {
  await waitFor(
    () => scrollEl.querySelector(`[data-item-id="${itemId}"]`)?.textContent?.includes(text) === true,
    `streaming text in ${itemId}`,
  );
  await waitForQuietBottom(scrollEl, `${itemId} growth settle`, QUIET_BOTTOM);
}

async function waitForDrain(pane: ThreadPane, id: string): Promise<void> {
  await waitFor(
    () => !pane.isItemSmoothing(id) && pane.revealBoundary === null,
    `smoother for ${id} to drain and the reveal gate to drop`,
  );
}

it('holds a restored bottom through later composer resizes until the reader takes over', async () => {
  const id = 'restore-late-composer';
  const { scrollEl } = await mountTimeline(id, seedTimelineItems(id, PROSE), QUIET_BOTTOM);
  const before = scrollEl.scrollTop;
  const inset = parseFloat(getComputedStyle(scrollEl).paddingBottom);
  scrollEl.style.paddingBottom = `${inset + 83}px`;
  await raf();
  await raf();
  expect(scrollEl.scrollTop - before).toBeCloseTo(83, 0);
  expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(DRIFT_PX);

  scrollEl.dispatchEvent(new WheelEvent('wheel', { bubbles: true, deltaY: -120 }));
  scrollEl.scrollTop -= 120;
  const parked = scrollEl.scrollTop;
  scrollEl.style.paddingBottom = `${inset + 136}px`;
  await raf();
  await raf();
  expect(scrollEl.scrollTop).toBe(parked);
});

describe('append after a quiet gap — the growth glides', () => {
  it('a sent message keeps gliding when composer padding changes during the append', async () => {
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const threadId = 'thread-send-composer-resize';
    const { pane, scrollEl } = await mountTimeline(
      threadId, seedTimelineItems(threadId, PROSE), QUIET_BOTTOM,
    );
    await sleep(SILENT_GAP_MS);
    const since = lastTraceSeq();
    // The sent message's row arrives on the wire with no provider turn
    // open yet.
    pane.applyProviderItemUpserts([makeItem({
      id: 'user:sent', threadId, turnIndex: 100, itemIndex: 0,
      kind: 'user_text', role: 'user', status: 'completed',
      summary: 'A multiline draft becomes the sent message. '.repeat(40),
    })]);
    await tick();
    await waitFor(() => getUiRenderTraceRecords().some((r) =>
      r.seq > since && r.label === 'scroll.write' && (r.data as Record<string, unknown>).caller === 'spring.tick'),
    'the send spring to begin');
    const before = scrollEl.scrollTop;
    // Matches the Windows trace: the content is unchanged while the
    // composer/rail publishes a 205px change in the usable viewport.
    scrollEl.style.paddingBottom = '205px';
    await raf();
    await raf();
    const writes = getUiRenderTraceRecords().filter((r) =>
      r.seq > since && r.label === 'scroll.write');
    expect(writes.filter((r) => (r.data as Record<string, unknown>).caller === 'contentRO.viewportShrink')).toHaveLength(0);
    expect(scrollEl.scrollTop - before).toBeLessThan(100);
    const opened = distanceToBottom(scrollEl);
    expect(opened).toBeGreaterThan(8);
    await expectGlide(scrollEl, opened, since);
  });

  it('A: prose -> first tool call of a new run', async () => {
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const THREAD_ID = 'thread-quiet-append-new-run';
    const { pane, scrollEl } = await mountTimeline(
      THREAD_ID,
      seedTimelineItems(THREAD_ID, PROSE),
      QUIET_BOTTOM,
    );
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);

    await sleep(SILENT_GAP_MS);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);

    const since = lastTraceSeq();
    pane.applyProviderItemUpserts([bash('quiet-a-bash', 100, THREAD_ID)]);
    await tick();

    const opened = distanceToBottom(scrollEl);
    expect(opened, 'the appended run row must open a real gap').toBeGreaterThan(8);
    await expectGlide(scrollEl, opened, since);
  });

  it('B: thinking -> next bash inside the live run', async () => {
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const THREAD_ID = 'thread-quiet-append-in-run';
    const items = seedTimelineItems(THREAD_ID, PROSE);
    items.push(bash('run-bash-0', 100, THREAD_ID, 'completed'));
    items.push(thinkingItem('run-think-0', 101, THREAD_ID, 'completed', THINKING_TEXT));
    items.push(thinkingItem('run-think-1', 102, THREAD_ID, 'completed', THINKING_TEXT));
    const { pane, scrollEl } = await mountTimeline(THREAD_ID, items, QUIET_BOTTOM);
    const run = scrollEl.querySelector('[data-testid="activity-run"]') as HTMLElement;
    expect(run).not.toBeNull();
    expect(run.dataset.live).toBe('true');

    await sleep(SILENT_GAP_MS);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);

    const since = lastTraceSeq();
    pane.applyProviderItemUpserts([bash('run-bash-1', 103, THREAD_ID)]);
    await tick();

    const opened = distanceToBottom(scrollEl);
    expect(opened, 'the appended row must open a real gap').toBeGreaterThan(8);
    await expectGlide(scrollEl, opened, since);
  });

  it('B-streamed: thinking streams and settles, silence, then bash lands beside a composer resize', async () => {
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const THREAD_ID = 'thread-quiet-append-streamed';
    const items = seedTimelineItems(THREAD_ID, PROSE);
    items.push(bash('s-bash-0', 100, THREAD_ID, 'completed'));
    const { pane, scrollEl } = await mountTimeline(THREAD_ID, items, QUIET_BOTTOM);

    // The real boundary: thinking streams through the smoother (clamped to 3
    // lines, so the late drain moves nothing), settles via the completion
    // patch, and then the tool executes silently.
    await streamThinking(pane, THREAD_ID, 's-think-0', 101);
    await waitForDrain(pane, 's-think-0');
    await sleep(SILENT_GAP_MS);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);

    const since = lastTraceSeq();
    pane.applyProviderItemUpserts([bash('s-bash-1', 102, THREAD_ID)]);
    // The ActivityRail's working-row resize lands beside the append in the
    // app; its RO fires after the flush. 'composer-geometry' is that seam.
    await tick();
    pane.scrollController?.observe('composer-geometry');

    const opened = distanceToBottom(scrollEl);
    expect(opened, 'the appended row must open a real gap').toBeGreaterThan(8);
    await expectGlide(scrollEl, opened, since);
  });

  it('C: viewport regrows as thinking settles, then the bash row appends onto the idle sentinel', async () => {
    // The no-silence boundary. While thinking streams clamped (no growth) the
    // spring sits SENTINEL-IDLE at the bottom, kept alive by per-frame
    // liveness stamps, holding the target it entered at. When the thinking
    // finishes, the ActivityRail's working row goes away — the scroller's
    // clientHeight grows, the bottom target drops, and the browser natively
    // clamps scrollTop down with it. If the bash row that lands next is the
    // same height as the rail row that left (both are theme constants at a
    // tool boundary), the target returns to within the sentinel's 1px entry
    // band and the stranded-oscillation recovery fires an instant snap over
    // what is really a composition change that must glide
    // (resolveContentDelivery's contentRO.oscillationSnap).
    //
    // The probe append makes the height coincidence deterministic: the first
    // bash row measures exactly what the second one will add.
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const THREAD_ID = 'thread-sentinel-shrink-append';
    const items = seedTimelineItems(THREAD_ID, PROSE);
    items.push(bash('c-bash-0', 100, THREAD_ID, 'completed'));
    const { pane, scrollEl, host } = await mountTimeline(THREAD_ID, items, QUIET_BOTTOM);

    // Probe: one appended bash row, measured once settled.
    const heightBeforeProbe = scrollEl.scrollHeight;
    pane.applyProviderItemUpserts([bash('c-bash-1', 101, THREAD_ID, 'completed')]);
    await tick();
    await waitForQuietBottom(scrollEl, 'probe bash row settle', QUIET_BOTTOM);
    const rowDelta = scrollEl.scrollHeight - heightBeforeProbe;
    expect(rowDelta, 'probe row must add real height').toBeGreaterThan(8);

    // Thinking streams clamped; the spring settles into its sentinel while
    // liveness stays fresh. Then the completion patch lands and the drain ends.
    await streamThinking(pane, THREAD_ID, 'c-think-0', 102);
    await waitForDrain(pane, 'c-think-0');
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);

    const since = lastTraceSeq();
    // The rail's working row disappears: viewport regrows by exactly one bash
    // row, the target drops, the browser clamps scrollTop to the new bottom.
    host.style.height = `${host.getBoundingClientRect().height + rowDelta}px`;
    await raf();
    pane.scrollController?.observe('composer-geometry');
    await raf();
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);

    pane.applyProviderItemUpserts([bash('c-bash-2', 103, THREAD_ID)]);
    await tick();

    const opened = distanceToBottom(scrollEl);
    expect(opened, 'the appended row must open a real gap').toBeGreaterThan(8);
    await expectGlide(scrollEl, opened, since);
  });

  it('B-queued: bash arrives while the thinking reveal is still draining', async () => {
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const THREAD_ID = 'thread-quiet-append-queued';
    const items = seedTimelineItems(THREAD_ID, PROSE);
    items.push(bash('q-bash-0', 100, THREAD_ID, 'completed'));
    const { pane, scrollEl } = await mountTimeline(THREAD_ID, items, QUIET_BOTTOM);

    // Slow chunks: the smoother is still draining when the tool call lands,
    // so the reveal gate withholds the bash row and releases it at drain end
    // — the user's own hypothesis for the boundary.
    const streaming = streamThinking(pane, THREAD_ID, 'q-think-0', 101, {
      chunks: 14,
      chunkMs: 90,
    });
    await sleep(350);
    const since = lastTraceSeq();
    pane.applyProviderItemUpserts([bash('q-bash-1', 102, THREAD_ID)]);
    await streaming;
    // The release happens when the drain catches up; from there the appended
    // row must glide in. Wait for the row to actually mount first.
    await waitFor(
      () => scrollEl.querySelector('[data-item-id="q-bash-1"]') !== null,
      'withheld bash row to be released',
    );

    const opened = distanceToBottom(scrollEl);
    await expectGlide(scrollEl, Math.max(opened, 9), since);
  });
});

/**
 * Shared fixture for the auto-collapse-vs-append incidents: a settled run
 * holding itself open (`openedLive`), pushed fully above the viewport by
 * later prose, with the reader quiet and pinned at the bottom and every
 * spring clock lapsed. Returns the held run's id, ready for a staged gate
 * transaction.
 *
 * The REAL auto-collapse gate runs in this project (IS_TEST keys on the
 * happy-dom marker, absent here), and left alone it would release the hold
 * itself the moment the run settles off-screen — quietly, before the staged
 * race. A user expansion inside the run pins it down: an expanded member
 * makes `readerEngagedWith` refuse the run, while a staged transaction's
 * DIRECT `releaseOpenedLive` still folds it — the engagement checks are
 * gate-side eligibility, not resolution inputs. The expansion specifically,
 * because the row OWNS the other two engagement facts while mounted: its
 * anchor effect re-nulls an un-escaped window pin and its snapshot saves
 * overwrite `escaped` every follow write, so neither survives the prose
 * flush. (A failed member used to be the pin here, but failure no longer
 * holds a run open — 2026-08-18.)
 */
async function mountHeldRunFixture(
  threadId: string,
): Promise<{ pane: ThreadPane; scrollEl: HTMLElement; heldRunId: string }> {
  const items = seedTimelineItems(threadId, PROSE);
  items.push(
    bash('race-run-a', 100, threadId, 'completed'),
    bash('race-run-b', 101, threadId, 'errored'),
    thinkingItem('race-think', 102, threadId, 'completed', THINKING_TEXT),
    bash('race-run-c', 103, threadId),
  );
  const { pane, scrollEl } = await mountTimeline(threadId, items, QUIET_BOTTOM);
  const held = pane.activityRuns.openedLiveRunIds();
  expect(held, 'the live run must hold itself open').toHaveLength(1);
  const heldRunId = held[0];

  // Engage the reader inside the run so the real gate refuses to release
  // the hold on its own before the staged race (see the fixture doc above).
  const pinItem = pane.getItemById('race-run-b');
  expect(pinItem, 'the errored bash must be loaded to pin the hold').toBeDefined();
  const pin = pane.retainExpansionStateFor(pinItem!);
  await pin.handle.expand().finally(pin.release);

  // One wire flush settles the run and grows prose past it, pushing the
  // run fully above the viewport (still mounted — the window buffer
  // reaches well past it). The hold survives settling: only the gate or a
  // reader's click retires it.
  const prose: Item[] = [];
  for (let i = 0; i < 6; i += 1) {
    const turnIndex = 104 + i;
    prose.push(
      makeItem({
        id: `race-prose-${i}`,
        threadId,
        turnIndex,
        itemIndex: 0,
        kind: 'assistant_text',
        role: 'assistant',
        status: 'completed',
        summary: `${PROSE.replyLead(turnIndex)}\n\n${PROSE.replyList}`,
        createdAt: turnIndex,
        updatedAt: turnIndex,
      }),
    );
  }
  pane.applyProviderItemUpserts([bash('race-run-c', 103, threadId, 'completed'), ...prose]);
  await tick();
  await waitForQuietBottom(scrollEl, 'prose growth past the settled run', QUIET_BOTTOM);
  expect(pane.activityRuns.openedLiveRunIds()).toContain(heldRunId);
  const runEl = scrollEl.querySelector('[data-testid="activity-run"]') as HTMLElement;
  expect(runEl, 'the run row must stay mounted for its fold to be an RO shrink').not.toBeNull();
  expect(
    runEl.getBoundingClientRect().bottom,
    'the settled run must sit fully above the viewport',
  ).toBeLessThan(scrollEl.getBoundingClientRect().top);

  await sleep(SILENT_GAP_MS);
  expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);
  return { pane, scrollEl, heldRunId };
}

describe('auto-collapse release vs streaming appends', () => {
  it('same-flush race: the released fold and the arriving tool call merge into one net-negative flush — the row still glides', async () => {
    // bug-report-20260731T141600Z: pinned at the bottom, zero interaction,
    // the auto-collapse gate released a settled run's openedLive hold and
    // the agent's next tool call landed in the flushes between the release
    // and the transaction's bottom restore (gate passes are inherently
    // append-adjacent — structural triggers schedule them). The fold above
    // the viewport and the append at the tail merged into ONE net-negative
    // content delivery: the browser's clamp landed the pinned reader on the
    // new row, every bottom-seeking write (engine anchor redirect, the
    // transaction's bottom restore, the pause-release repin) confirmed the
    // clamped position, and the armed structural spring found zero distance
    // — the row teleported in. The fix is three yields to the
    // structural-append one-shot; this drives the gate's exact call shape
    // with the append in the SAME task and holds it to the glide contract.
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const THREAD_ID = 'thread-collapse-append-race';
    const { pane, scrollEl, heldRunId } = await mountHeldRunFixture(THREAD_ID);

    // The incident interleaving in one synchronous task: the release's
    // anchored transaction (the registry's own — `releaseOpenedLive` runs
    // the batch inside a yield-takeover hold) frees the hold, and the next
    // tool call lands before the transaction's post-flush restore runs.
    const since = lastTraceSeq();
    const heightBefore = scrollEl.scrollHeight;
    pane.activityRuns.releaseOpenedLive([heldRunId]);
    pane.applyProviderItemUpserts([bash('race-tail', 110, THREAD_ID)]);
    await tick();
    await raf();

    expect(pane.activityRuns.openedLiveRunIds()).not.toContain(heldRunId);
    const opened = distanceToBottom(scrollEl);
    expect(opened, 'the appended row must open a real gap').toBeGreaterThan(8);
    await expectGlide(scrollEl, opened, since);

    // Fixture guard, asserted on the settled end state (the appended row's
    // estimate raises scrollHeight in the flush itself, while the fold's RO
    // shrink lands a frame later): the released fold must outweigh the
    // appended row, so the race's net content delta is negative — the
    // incident's defining feature. If this ever reads positive, the fixture
    // has stopped exercising the race.
    expect(
      scrollEl.scrollHeight,
      'the released fold must outweigh the appended row (net-negative race)',
    ).toBeLessThan(heightBefore);
  });

  it('settle window: the restore navigation dies on arrival, so tail growth resuming right after the release glides', async () => {
    // bug-report-20260731T211929Z: the stream stalls mid-prose, the gate
    // releases in the quiet, and the stream resumes ~75ms later — INSIDE
    // the 150ms settle window of the restore's scrollToIndex navigation.
    // The navigation's own last write is where scrollTop sits (the
    // takeover guard passes) and the regrowing LAST row keeps moving its
    // align-end target, so each growth flush re-fired the stale navigation
    // as a tagged instant write: the resumed prose SNAPPED down for two
    // flushes before the spring got the viewport back — the reported
    // stutter-then-yank. The fix is growth exclusion in
    // indexScrollConvergence.ts: once a pass has written
    // against a MEASURED destination row, the destination's own growth
    // past that baseline is excluded from later align-end targets, so a
    // growth-only pass goes quiet while ΔOffset holds (a fold's RO
    // landing above) still converge.
    //
    // The growth must be IN the tail row (the incident's streaming prose):
    // an appended row below the navigation's index does not move an
    // align-end target and never re-fires it. And the discriminator must
    // be the trace, not the glide contract: the re-fire only eats part of
    // each trip (the estimate-vs-measured remainder still glides), so
    // expectGlide alone stays green over the yank. Nothing calls
    // scrollToIndex after the resume, so any virtualizer.scrollTarget
    // write past that point IS the stale navigation chasing the tail.
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const THREAD_ID = 'thread-collapse-settle-window';
    const { pane, scrollEl, heldRunId } = await mountHeldRunFixture(THREAD_ID);

    // The incident's tail: prose actively mid-stream (status streaming),
    // stalled with every spring clock lapsed.
    pane.applyProviderItemUpserts([
      makeItem({
        id: 'race-stream',
        threadId: THREAD_ID,
        turnIndex: 110,
        itemIndex: 0,
        kind: 'assistant_text',
        role: 'assistant',
        status: 'streaming',
        summary: '',
        createdAt: 110,
        updatedAt: 110,
      }),
    ]);
    await tick();
    pane.applyItemDelta({
      threadId: THREAD_ID,
      itemId: 'race-stream',
      kind: 'assistant_text',
      delta: PROSE.replyLead(110),
      updatedAt: 111,
    });
    // No drain wait: the item deliberately STAYS streaming through the
    // stall (the incident's mid-prose pause), and a streaming item's
    // smoother stays armed for more input. Quiet-at-bottom is the actual
    // precondition — the reveal has visually caught up.
    await waitForStreamingText(scrollEl, 'race-stream', PROSE.replyLead(110));
    await sleep(SILENT_GAP_MS);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);

    // The release's transaction alone this time (the registry's own hold):
    // no append in flight, so the bottom restore runs (no yield) and plants
    // its navigation.
    const heightBefore = scrollEl.scrollHeight;
    pane.activityRuns.releaseOpenedLive([heldRunId]);
    await tick();
    // Two frames: the restore's write has landed AND the fold's RO shrink
    // has delivered (the incident had ~75ms between them), so the
    // navigation has survived one post-arrival engine update when the
    // stream resumes — still well inside the 150ms settle window.
    await raf();
    await raf();
    expect(pane.activityRuns.openedLiveRunIds()).not.toContain(heldRunId);
    expect(
      scrollEl.scrollHeight,
      'the release must fold the run before the stream resumes',
    ).toBeLessThan(heightBefore);
    expect(distanceToBottom(scrollEl)).toBeLessThanOrEqual(2);
    const heightAfterFold = scrollEl.scrollHeight;

    // The stream resumes: the TAIL ROW regrows through the real reveal
    // machinery, inside the navigation's settle window.
    const resumeSince = lastTraceSeq();
    pane.applyItemDelta({
      threadId: THREAD_ID,
      itemId: 'race-stream',
      kind: 'assistant_text',
      delta: `\n\n${PROSE.replyLead(111)}\n\n${PROSE.replyList}`,
      updatedAt: 112,
    });
    await waitForStreamingText(scrollEl, 'race-stream', 'inline code');

    const navWrites = getUiRenderTraceRecords().filter(
      (r) =>
        r.seq > resumeSince &&
        r.label === 'scroll.write' &&
        (r.data as Record<string, unknown>)?.caller === 'virtualizer.scrollTarget',
    );
    expect(
      navWrites.map((r) => JSON.stringify(r.data)),
      'the restore navigation must not re-fire on resumed tail growth',
    ).toEqual([]);
    expect(
      scrollEl.scrollHeight,
      'the resumed stream must have regrown the tail row',
    ).toBeGreaterThan(heightAfterFold + 40);
  });

  it('escaped reader above bottom: offscreen auto-collapse release emits no scrollToIndex and holds reading position through collapse and streaming growth', async () => {
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const THREAD_ID = 'thread-escaped-release-holds-position';
    const { pane, scrollEl, heldRunId } = await mountHeldRunFixture(THREAD_ID);

    // Mount an actively streaming final assistant report below the held run.
    pane.applyProviderItemUpserts([
      makeItem({
        id: 'final-report',
        threadId: THREAD_ID,
        turnIndex: 110,
        itemIndex: 0,
        kind: 'assistant_text',
        role: 'assistant',
        status: 'streaming',
        summary: '',
        createdAt: 110,
        updatedAt: 110,
      }),
    ]);
    await tick();
    pane.applyItemDelta({
      threadId: THREAD_ID,
      itemId: 'final-report',
      kind: 'assistant_text',
      delta: `${PROSE.replyLead(110)}\n\n${PROSE.replyLead(111)}\n\n${PROSE.replyList}`,
      updatedAt: 111,
    });
    await waitForStreamingText(scrollEl, 'final-report', 'inline code');

    // Reader scrolls up slightly (d ~ 180px above bottom) with the trackpad
    // while output is still streaming.
    const ESCAPE_OFFSET_PX = 180;
    scrollEl.dispatchEvent(new WheelEvent('wheel', { deltaY: -120, bubbles: true }));
    scrollEl.scrollTop = Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight - ESCAPE_OFFSET_PX);
    scrollEl.dispatchEvent(new Event('scroll'));
    await raf();
    await raf();

    const distBeforeRelease = distanceToBottom(scrollEl);
    expect(distBeforeRelease).toBeGreaterThan(120);

    // Record the top visible row and its viewport-relative top edge before the collapse.
    const scrollerRect = scrollEl.getBoundingClientRect();
    const rowsBefore = Array.from(scrollEl.querySelectorAll<HTMLElement>('[data-row-index]'));
    const anchorRow = rowsBefore.find((el) => {
      const r = el.getBoundingClientRect();
      return r.bottom > scrollerRect.top + 4 && r.top <= scrollerRect.top + 4;
    });
    expect(anchorRow, 'must have a visible row spanning the viewport top').toBeDefined();
    const anchorIndex = anchorRow!.dataset.rowIndex!;
    const anchorTopBefore = anchorRow!.getBoundingClientRect().top;

    // Trigger the unasked offscreen auto-collapse release while streaming continues.
    const releaseSince = lastTraceSeq();
    const heightBeforeRelease = scrollEl.scrollHeight;
    pane.activityRuns.releaseOpenedLive([heldRunId]);
    await tick();
    await raf();
    await raf();
    await raf();

    expect(pane.activityRuns.openedLiveRunIds()).not.toContain(heldRunId);
    expect(scrollEl.scrollHeight).toBeLessThan(heightBeforeRelease);

    // Continue streaming into the final report after the release.
    pane.applyItemDelta({
      threadId: THREAD_ID,
      itemId: 'final-report',
      kind: 'assistant_text',
      delta: `\n\n${PROSE.replyLead(112)}\n\n${PROSE.replyLead(113)}\n\n${PROSE.replyList}`,
      updatedAt: 112,
    });
    await sleep(250);
    await raf();
    await raf();

    // Unasked release on an escaped reader must NEVER issue virtualizer.scrollTarget
    // placements; relative engine compensation alone holds the viewport stationary.
    const navWrites = getUiRenderTraceRecords().filter(
      (r) =>
        r.seq > releaseSince &&
        r.label === 'scroll.write' &&
        (r.data as Record<string, unknown>)?.caller === 'virtualizer.scrollTarget',
    );
    expect(
      navWrites.map((r) => JSON.stringify(r.data)),
      'escaped release must not issue virtualizer.scrollTarget placements',
    ).toEqual([]);

    const anchorAfter = scrollEl.querySelector<HTMLElement>(
      `[data-row-index="${CSS.escape(anchorIndex)}"]`,
    );
    expect(anchorAfter, 'anchor row must remain mounted').not.toBeNull();
    expect(
      Math.abs(anchorAfter!.getBoundingClientRect().top - anchorTopBefore),
      `top visible row must stay stationary within 1px\n${scrollTraceSince(releaseSince)}`,
    ).toBeLessThanOrEqual(1.5);
    expect(distanceToBottom(scrollEl)).toBeGreaterThan(distBeforeRelease);
  });

  it('escaped reader straddling a streaming volatile markdown tail sees zero spurious compensation when blocks seal', async () => {
    setUiRenderTraceEnabled(true);
    clearUiRenderTrace();
    const THREAD_ID = 'thread-escaped-volatile-reading-anchor';
    const seedItems = seedTimelineItems(THREAD_ID, PROSE);
    const { pane, scrollEl } = await mountTimeline(THREAD_ID, seedItems, QUIET_BOTTOM);

    // Stream a tall assistant message whose single open block in .md-volatile
    // exceeds the viewport height so the viewport top can genuinely straddle
    // inside .md-volatile while escaped.
    const longParagraph = Array.from({ length: 45 }, (_, i) =>
      `Streaming sentence ${i} inside the volatile tail of the active assistant report so this single unsealed block spans well beyond one full viewport height.`,
    ).join(' ');
    pane.applyProviderItemUpserts([
      makeItem({
        id: 'stream-volatile',
        threadId: THREAD_ID,
        turnIndex: 120,
        itemIndex: 0,
        kind: 'assistant_text',
        role: 'assistant',
        status: 'streaming',
        summary: longParagraph,
        createdAt: 120,
        updatedAt: 120,
      }),
    ]);
    await tick();
    await waitForQuietBottom(scrollEl, 'initial volatile tail', QUIET_BOTTOM);

    const volatileEl = scrollEl.querySelector<HTMLElement>('.md-volatile');
    expect(volatileEl).not.toBeNull();
    expect(volatileEl!.hasAttribute('data-reading-anchor-unstable')).toBe(true);
    expect(
      volatileEl!.getBoundingClientRect().height,
      'volatile tail must exceed viewport height so the viewport top can straddle inside it',
    ).toBeGreaterThan(scrollEl.clientHeight + 80);

    // Escape and position the viewport top strictly inside .md-volatile so
    // document.elementFromPoint at viewport top lands on its index-0 block.
    const scrollerRect = scrollEl.getBoundingClientRect();
    const volatileRect = volatileEl!.getBoundingClientRect();
    const targetTop = Math.max(0, scrollEl.scrollTop + (volatileRect.top - scrollerRect.top) + 40);
    scrollEl.dispatchEvent(new WheelEvent('wheel', { deltaY: -120, bubbles: true }));
    scrollEl.scrollTop = targetTop;
    scrollEl.dispatchEvent(new Event('scroll'));
    await raf();
    await raf();

    const hitAtTop = document.elementFromPoint(
      scrollerRect.left + scrollerRect.width / 2,
      scrollerRect.top + scrollEl.clientTop + 1,
    );
    expect(
      hitAtTop && volatileEl!.contains(hitAtTop),
      'viewport top must hit inside .md-volatile before sealing',
    ).toBe(true);

    const scrollTopBeforeSeal = scrollEl.scrollTop;
    const sealSince = lastTraceSeq();

    // Append paragraph breaks + more content so the first block seals into
    // .md-committed and .md-volatile reuses its index-0 block slot for the new
    // trailing block below the sealed paragraph.
    pane.applyItemDelta({
      threadId: THREAD_ID,
      itemId: 'stream-volatile',
      kind: 'assistant_text',
      delta: `\n\n${PROSE.replyLead(21)}\n\n${PROSE.replyLead(22)}\n\n${PROSE.replyList}`,
      updatedAt: 122,
    });
    await sleep(400);
    await raf();
    await raf();

    const compRecords = getUiRenderTraceRecords().filter(
      (r) =>
        r.seq > sealSince &&
        r.label === 'scroll.engineCompensation' &&
        Math.abs(Number((r.data as Record<string, unknown>)?.delta ?? 0)) > 0,
    );
    expect(
      compRecords.map((r) => JSON.stringify(r.data)),
      `sealing volatile blocks must not trigger downward straddle compensation\n${scrollTraceSince(sealSince)}`,
    ).toEqual([]);
    expect(Math.abs(scrollEl.scrollTop - scrollTopBeforeSeal)).toBeLessThanOrEqual(1);
  });
});
