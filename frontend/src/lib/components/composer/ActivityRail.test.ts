import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import { tick } from 'svelte';
// The rail's visibility predicate + background controller live in its
// host (Composer, via createActivityRailHost); the fixture wires the
// rail exactly like Composer does so these tests exercise the
// production predicate.
import ActivityRailHost from '../../../test/mocks/ActivityRailTestHost.svelte';
import type { UserInputRequest } from '../../types/events';
import { buildPane, makeItem, makeThread } from '../../../test/helpers/chat';
import { loadSettingsFixture } from '../../../test/helpers/settingsFixture';
import { makeSettings } from '../../../test/helpers/settings';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { getSettings } from '../../stores/settings.svelte';
import { getToasts, removeToast } from '../../stores/toast.svelte';
import { applyCompactingState } from '../../stores/compactingState.svelte';
import { BUILTIN_WORKING_LABELS } from '../../workingIndicator/builtinLabels';
import { BUILTIN_SPRITES } from '../../workingIndicator/catalog';
import { replaceQueueForThread } from '../../stores/sendQueue.svelte';
import { LIVE_TODO_AUTOHIDE_MS } from '../../stores/liveTodoState.svelte';
import type { QueueItem } from '../../stores/sendQueue.svelte';
import { applyItemStreamEvent, flushItemEventQueue } from '../../stores/eventsItemStream';
import { applyBackgroundTrayEvent } from '../../stores/eventsBackgroundTray';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { setProviderRateLimits } from '../../stores/rateLimitsInfo.svelte';
import { UsageBucket } from '../../stores/bindings';
import { TRAY_LATEST_TOOL_META } from '../../utils/codexTrayProjection';

function backgroundLaunch(overrides = {}) {
  return makeItem({
    id: 'bg-launch',
    kind: 'tool_call',
    role: 'assistant',
    isBackground: true,
    status: 'running',
    summary: 'Bash: sleep 30',
    toolName: 'Bash',
    payloadKind: 'command_output',
    payloadId: 'pay-bg-1',
    payloadMeta: JSON.stringify({ exitCode: 0, lineCount: 0 }),
    createdAt: Date.now() - 1_000,
    updatedAt: Date.now() - 1_000,
    ...overrides,
  });
}

function enqueueSimple(threadId: string, message: string): void {
  const item: QueueItem = {
    id: `queue:${message}-${Math.random()}`,
    threadId,
    message,
    attachmentIds: [],
    sourceProposedPlan: null,
    revisionSourceProposedPlan: null,
    enqueuedAt: Date.now(),
  };
  replaceQueueForThread(threadId, [item]);
}

describe('<ActivityRail>', () => {
  beforeEach(() => {
    for (const toast of Array.from(getToasts())) removeToast(toast.id);
    setBindingMock('ListLiveBackgroundTasks', async () => []);
    // No agents: an unanswered read would show the Agents segment's error.
    setBindingMock('ListThreadAgentRows', async () => ({ rows: [], hidden: false }));
    setBindingMock('ListThreadPastAgentRows', async () => ({ rows: [], total: 0 }));
    setBindingMock('StopClaudeTask', async () => true);
    setBindingMock('StopBackgroundTasks', async (_threadId: unknown, launchIds: string[]) =>
      launchIds.map((launchItemId) => ({ launchItemId, outcome: 'stopping' })));
    setBindingMock('TerminateCodexBackgroundTerminal', async () => true);
  });

  afterEach(() => {
    vi.useRealTimers();
    setCompactLayoutForTest(false);
  });

  it('renders nothing when idle, no todos, no background', async () => {
    const pane = await buildPane();
    const { queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect(queryByTestId('activity-rail')).toBeNull();
  });

  it('shows the working segment with elapsed timer when a turn is active', async () => {
    const pane = await buildPane();
    pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect(await findByTestId('activity-rail')).toBeInTheDocument();
    expect(await findByTestId('activity-rail-working')).toBeInTheDocument();
    expect(await findByTestId('activity-rail-working-elapsed')).toBeInTheDocument();
    expect(queryByTestId('activity-rail-working-bridge')).toBeNull();
    // Hairline + LED chase mount whenever a turn is active.
    expect(await findByTestId('activity-rail-hairline')).toBeInTheDocument();
    const leds = await findByTestId('activity-rail-working-leds');
    expect(leds.classList.contains('working-leds')).toBe(true);
    expect(leds.querySelectorAll('.working-led')).toHaveLength(3);
  });

  it('mounts the hairline and LEDs in the bridge state too (queue item, no active turn)', async () => {
    const pane = await buildPane();
    enqueueSimple(pane.threadId!, 'queued bridge');
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect(await findByTestId('activity-rail-hairline')).toBeInTheDocument();
    expect(await findByTestId('activity-rail-working-leds')).toBeInTheDocument();
  });

  it('renders static LEDs in low power mode (hairline still shows — it never animates)', async () => {
    // The LED chase is the working segment's only standing animation;
    // low-power mode drops the chase class so the LEDs rest at base
    // opacity. The hairline is static CSS, so unlike the old shimmer
    // it is NOT suppressed by low-power mode.
    getSettings().lowPowerMode = true;
    const pane = await buildPane();
    pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect(await findByTestId('activity-rail-working')).toBeInTheDocument();
    expect(await findByTestId('activity-rail-hairline')).toBeInTheDocument();
    const leds = await findByTestId('activity-rail-working-leds');
    expect(leds.classList.contains('working-leds')).toBe(false);
    expect(leds.querySelectorAll('.working-led')).toHaveLength(3);
  });

  it('does not mount the hairline when only todos are visible (rail visible, isWorking false)', async () => {
    // Guards against a regression that hangs the working indicator off
    // `railVisible` instead of the stricter `isWorking` predicate.
    const pane = await buildPane();
    pane.setLiveTodo([{ step: 'one', status: 'inProgress' }]);
    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect(await findByTestId('activity-rail')).toBeInTheDocument();
    expect(queryByTestId('activity-rail-hairline')).toBeNull();
    expect(queryByTestId('activity-rail-working-leds')).toBeNull();
  });

  it('shows the Todos toggle and counts when a liveTodo snapshot is present', async () => {
    const pane = await buildPane();
    pane.setLiveTodo([
      { step: 'Refactor send pipeline', status: 'inProgress' },
      { step: 'Migrate dispatcher tests', status: 'inProgress' },
      { step: 'Update wire contract docs', status: 'pending' },
      { step: 'Read flush_queue.go for context', status: 'completed' },
    ]);
    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    const toggle = await findByTestId('activity-rail-todos-toggle');
    expect(toggle).toBeInTheDocument();
    // Pill is `completed/total`, so 1 completed of 4 total → "1/4".
    expect((await findByTestId('activity-rail-todos-count')).textContent?.trim()).toBe('1/4');
    // Body collapsed by default.
    expect(queryByTestId('activity-rail-todos-body')).toBeNull();

    await fireEvent.click(toggle);
    await tick();
    expect(await findByTestId('activity-rail-todos-body')).toBeInTheDocument();
    expect(await findByTestId('activity-rail-todos-list')).toBeInTheDocument();
  });

  it('shows N/N in the count pill when every step is completed', async () => {
    // Regression: the numerator counts completed steps, so "all done"
    // reads N/N — not 0/N, which was the symptom when the pill was
    // wired to in-progress count.
    const pane = await buildPane();
    pane.setLiveTodo([
      { step: 'one', status: 'completed' },
      { step: 'two', status: 'completed' },
      { step: 'three', status: 'completed' },
    ]);
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect((await findByTestId('activity-rail-todos-count')).textContent?.trim()).toBe('3/3');
  });

  it('renders the stepped spinner (not animate-spin) on the in-progress row only', async () => {
    // The in-progress indicator is a standing animation — it lives for
    // the whole todo, not a transient loading flash — so it must be the
    // spoked steps(12) spinner, never a continuous animate-spin (see
    // primitives/SteppedSpinner.svelte and the app.css --animate-pulse
    // note for the frame-production incident behind this).
    const pane = await buildPane();
    pane.setLiveTodo([
      { step: 'active', status: 'inProgress' },
      { step: 'queued', status: 'pending' },
      { step: 'done', status: 'completed' },
    ]);
    const { container, findByTestId, queryAllByTestId } = render(ActivityRailHost, {
      props: { pane },
    });
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-todos-toggle'));
    await tick();

    const spinners = queryAllByTestId('stepped-spinner');
    expect(spinners).toHaveLength(1);
    expect(spinners[0].classList.contains('stepped-spin')).toBe(true);
    expect(container.querySelector('.animate-spin')).toBeNull();
  });

  it('renders the in-progress spinner static in low power mode', async () => {
    // Same contract as the working-LED chase: low-power mode drops
    // standing animations. The glyph stays (the row still reads as
    // active); only the rotation stops.
    getSettings().lowPowerMode = true;
    const pane = await buildPane();
    pane.setLiveTodo([{ step: 'active', status: 'inProgress' }]);
    const { findByTestId, queryAllByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-todos-toggle'));
    await tick();

    const spinners = queryAllByTestId('stepped-spinner');
    expect(spinners).toHaveLength(1);
    expect(spinners[0].classList.contains('stepped-spin')).toBe(false);
  });

  it('renders the owner badge only on Task* rows that were claimed', async () => {
    // The Claude Code 2.1.150+ Task* family threads an `owner` field
    // through the snapshot. The visual is added-only: empty owner
    // matches the pre-Task* TodoWrite rendering (no badge);
    // non-empty owner surfaces as a pill so multi-agent / teammate
    // ownership is visible at a glance.
    const pane = await buildPane();
    pane.setLiveTodo([
      { step: 'Solo task', status: 'inProgress' },
      { step: 'Claimed task', status: 'pending', owner: 'helper-agent' },
    ]);
    const { findByTestId, findAllByTestId } = render(ActivityRailHost, {
      props: { pane },
    });
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-todos-toggle'));
    await tick();

    const badges = await findAllByTestId('activity-rail-todos-owner');
    expect(badges).toHaveLength(1);
    expect(badges[0].textContent?.trim()).toBe('(helper-agent)');
  });

  it('renders no owner badge when every step has an empty/missing owner', async () => {
    // Parity with the legacy TodoWrite + Codex update_plan rendering:
    // an entry without an owner must not produce a chip, layout
    // shift, or empty wrapper. This is the load-bearing "match the
    // previous behavior" guarantee.
    const pane = await buildPane();
    pane.setLiveTodo([
      { step: 'first', status: 'inProgress' },
      { step: 'second', status: 'pending', owner: '' },
    ]);
    const { findByTestId, queryAllByTestId } = render(ActivityRailHost, {
      props: { pane },
    });
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-todos-toggle'));
    await tick();

    expect(queryAllByTestId('activity-rail-todos-owner')).toHaveLength(0);
  });

  it('shows the Background toggle and expanded body with rows when tasks are running', async () => {
    const launch = backgroundLaunch();
    setBindingMock('ListLiveBackgroundTasks', async () => [launch]);
    const pane = await buildPane();
    pane.upsertItem(launch);

    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();

    const toggle = await findByTestId('activity-rail-background-toggle');
    expect(toggle).toBeInTheDocument();
    expect((await findByTestId('activity-rail-background-count')).textContent?.trim()).toBe('1');
    expect(queryByTestId('activity-rail-background-body')).toBeNull();

    await fireEvent.click(toggle);
    await tick();
    expect(await findByTestId('activity-rail-background-body')).toBeInTheDocument();
    expect(await findByTestId('background-task-tray-row')).toBeInTheDocument();
  });

  it('opens Todos and Background independently', async () => {
    const launch = backgroundLaunch();
    setBindingMock('ListLiveBackgroundTasks', async () => [launch]);
    const pane = await buildPane();
    pane.upsertItem(launch);
    pane.setLiveTodo([{ step: 'one', status: 'inProgress' }]);

    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();

    await fireEvent.click(await findByTestId('activity-rail-todos-toggle'));
    await tick();
    expect(queryByTestId('activity-rail-todos-body')).not.toBeNull();
    expect(queryByTestId('activity-rail-background-body')).toBeNull();

    await fireEvent.click(await findByTestId('activity-rail-background-toggle'));
    await tick();
    expect(queryByTestId('activity-rail-todos-body')).not.toBeNull();
    expect(queryByTestId('activity-rail-background-body')).not.toBeNull();

    // Closing Todos leaves Background open.
    await fireEvent.click(await findByTestId('activity-rail-todos-toggle'));
    await tick();
    expect(queryByTestId('activity-rail-todos-body')).toBeNull();
    expect(queryByTestId('activity-rail-background-body')).not.toBeNull();
  });

  it('hides the working timer when neither active nor bridging', async () => {
    // Only a liveTodo set — rail visible, but the Working segment must
    // not render.
    const pane = await buildPane();
    pane.setLiveTodo([{ step: 'one', status: 'inProgress' }]);
    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect(await findByTestId('activity-rail')).toBeInTheDocument();
    expect(queryByTestId('activity-rail-working')).toBeNull();
  });

  it('per-thread expansion state survives a thread switch', async () => {
    const threadA = makeThread({ id: 'thread-A' });
    const threadB = makeThread({ id: 'thread-B' });
    setBindingMock('SwitchThread', async (id: unknown) => {
      const target = id === 'thread-B' ? threadB : threadA;
      return target;
    });
    const pane = await buildPane(threadA);
    pane.setLiveTodo([{ step: 'one', status: 'inProgress' }]);

    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();

    // Open Todos on thread A.
    await fireEvent.click(await findByTestId('activity-rail-todos-toggle'));
    await tick();
    expect(queryByTestId('activity-rail-todos-body')).not.toBeNull();

    // Switch to thread B — fresh per-thread default is collapsed.
    await pane.switchThread(threadB);
    pane.setLiveTodo([{ step: 'other', status: 'inProgress' }]);
    await tick();
    expect(queryByTestId('activity-rail-todos-body')).toBeNull();

    // Switch back to thread A — Todos remembered as open.
    await pane.switchThread(threadA);
    pane.setLiveTodo([{ step: 'one', status: 'inProgress' }]);
    await tick();
    expect(queryByTestId('activity-rail-todos-body')).not.toBeNull();
  });

  it('keeps one width-reserved label when the pending-send bridge becomes an active turn', async () => {
    const pane = await buildPane();
    enqueueSimple(pane.threadId!, 'queued follow-up');

    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect(await findByTestId('activity-rail')).toBeInTheDocument();
    expect(await findByTestId('activity-rail-working')).toBeInTheDocument();
    const label = await findByTestId('activity-rail-working-label');
    const elapsed = await findByTestId('activity-rail-working-elapsed');
    expect(elapsed).toHaveClass('invisible');
    expect(elapsed).toHaveAttribute('aria-hidden', 'true');

    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: Date.now() });
    await tick();

    expect(await findByTestId('activity-rail-working-label')).toBe(label);
    expect(await findByTestId('activity-rail-working-elapsed')).toBe(elapsed);
    expect(elapsed).not.toHaveClass('invisible');
    expect(elapsed).toHaveAttribute('aria-hidden', 'false');
  });

  it('sorts todo steps in-progress -> pending -> completed and preserves wire order within buckets', async () => {
    const pane = await buildPane();
    pane.setLiveTodo([
      { step: 'one', status: 'completed' },
      { step: 'two', status: 'pending' },
      { step: 'three', status: 'inProgress' },
      { step: 'four', status: 'completed' },
      { step: 'five', status: 'pending' },
    ]);
    pane.toggleActivityRailTodos();

    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();

    const list = await findByTestId('activity-rail-todos-list');
    const labels = Array.from(list.querySelectorAll('li')).map((li) => li.textContent?.trim() ?? '');
    // inProgress first; then pending in wire order; then completed in wire order.
    expect(labels).toEqual(['three', 'two', 'five', 'one', 'four']);
  });

  it('truncates the todo list at 5 entries and toggles the rest via show-more/show-less', async () => {
    const pane = await buildPane();
    pane.setLiveTodo([
      { step: 's1', status: 'pending' },
      { step: 's2', status: 'pending' },
      { step: 's3', status: 'pending' },
      { step: 's4', status: 'pending' },
      { step: 's5', status: 'pending' },
      { step: 's6', status: 'pending' },
      { step: 's7', status: 'pending' },
    ]);
    pane.toggleActivityRailTodos();

    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();

    const list = await findByTestId('activity-rail-todos-list');
    expect(list.querySelectorAll('li').length).toBe(5 + 1); // 5 steps + show-more row
    const showMore = await findByTestId('activity-rail-todos-show-more');
    expect(showMore.textContent?.trim()).toBe('Show 2 more…');

    await fireEvent.click(showMore);
    await tick();
    expect(list.querySelectorAll('li').length).toBe(7 + 1); // 7 steps + show-less row
    expect(queryByTestId('activity-rail-todos-show-more')).toBeNull();
    const showLess = await findByTestId('activity-rail-todos-show-less');
    expect(showLess.textContent?.trim()).toBe('Show less');

    await fireEvent.click(showLess);
    await tick();
    expect(list.querySelectorAll('li').length).toBe(5 + 1); // 5 steps + show-more row
    expect(queryByTestId('activity-rail-todos-show-less')).toBeNull();
    expect((await findByTestId('activity-rail-todos-show-more')).textContent?.trim()).toBe('Show 2 more…');
  });

  it('renders the in-progress preview alongside the Todos toggle', async () => {
    const pane = await buildPane();
    pane.setLiveTodo([
      { step: 'finished prep', status: 'completed' },
      { step: 'rebalance loader windows', status: 'inProgress' },
      { step: 'queued cleanup', status: 'pending' },
    ]);
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    const preview = await findByTestId('activity-rail-todos-preview');
    expect(preview.textContent?.trim()).toBe('rebalance loader windows');
  });

  it('keeps the row single-line and steps down a measured density ladder: the preview and verb go first, the segment names last', async () => {
    // jsdom has no layout engine, so assert the CSS contract directly.
    // The composer reserves exactly one row of height for this rail
    // (composer-activity-reserve in Composer.svelte), so the row must
    // never wrap; narrow panes squeeze the todos preview instead. The
    // preview must also not hide behind a viewport breakpoint (sm:) —
    // pane width and viewport width are independent in split layouts.
    // The row carries the measured rung, and each word that a rung gives
    // up is tagged for the rung's selector (ActivityRail.svelte's style
    // block). The measured rung itself is covered by densityLadder.test.ts.
    const launch = backgroundLaunch();
    setBindingMock('ListLiveBackgroundTasks', async () => [launch]);
    const pane = await buildPane();
    pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
    pane.setLiveTodo([
      { step: 'a very long in-progress step that would otherwise wrap the rail', status: 'inProgress' },
    ]);
    pane.upsertItem(launch);

    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();

    const row = (await findByTestId('activity-rail')).querySelector<HTMLElement>(':scope > div');
    expect(row).not.toBeNull();
    expect(row!.hasAttribute('data-activity-rail-row')).toBe(true);
    expect(row!.classList.contains('flex')).toBe(true);
    expect(row!.classList.contains('flex-wrap')).toBe(false);

    expect((await findByTestId('activity-rail-working')).classList.contains('shrink-0')).toBe(true);
    expect((await findByTestId('activity-rail-background-toggle')).classList.contains('shrink-0')).toBe(true);

    // The todos toggle is the one segment allowed to shrink; its preview
    // gives up width first via text-overflow ellipsis.
    const todosToggle = await findByTestId('activity-rail-todos-toggle');
    expect(todosToggle.classList.contains('shrink-0')).toBe(false);
    expect(todosToggle.classList.contains('min-w-max')).toBe(true);
    expect(todosToggle.classList.contains('overflow-hidden')).toBe(false);
    const preview = await findByTestId('activity-rail-todos-preview');
    expect(preview.classList.contains('truncate')).toBe(true);
    expect(preview.classList.contains('hidden')).toBe(false);

    expect(row!.dataset.density).toBe('full');
    expect(preview.hasAttribute('data-activity-rail-preview')).toBe(true);
    expect(todosToggle.hasAttribute('data-activity-rail-shrinker')).toBe(true);
    expect((await findByTestId('activity-rail-working-label')).querySelector('[data-activity-rail-label]')).not.toBeNull();
    const names = Array.from(row!.querySelectorAll('[data-activity-rail-name]')).map((el) => el.textContent);
    expect(names).toEqual(['Todos', 'Background']);
    // The counts and the timer are never tagged: they survive every rung.
    expect((await findByTestId('activity-rail-todos-count')).hasAttribute('data-activity-rail-name')).toBe(false);
    expect((await findByTestId('activity-rail-working-elapsed')).closest('[data-activity-rail-label]')).toBeNull();
  });

  it('carries the usage chip at its right end under compact, and not on desktop', async () => {
    const pane = await buildPane(makeThread({ isDraft: false }));
    // After buildPane: its pane mocks default GetUsageStats to no buckets.
    setBindingMock('GetUsageStats', async () => [new UsageBucket({
      bucket: '', inputTokens: 1000, outputTokens: 500, cacheReadInputTokens: 0,
      cacheCreationInputTokens: 0, reasoningOutputTokens: 0, costUsd: 0.32, turnCount: 3, unpricedRows: 0,
    })]);
    pane.setLiveTodo([{ step: 'in flight', status: 'inProgress' }]);
    const desktop = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect(desktop.queryByTestId('activity-rail-usage')).toBeNull();
    desktop.unmount();

    setCompactLayoutForTest(true);
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    const usage = await findByTestId('activity-rail-usage');
    expect(usage.classList.contains('ml-auto')).toBe(true);
    expect(usage.classList.contains('shrink-0')).toBe(true);
    const chip = await findByTestId('usage-chip-trigger');
    expect(chip.textContent?.trim()).toBe('500');
    // The chip wears the rail's chip box so the row stays the height twin
    // of the composer's reservation spacer.
    expect(chip.className).toContain('px-1.5 py-0.5');
    expect(chip.className).not.toContain('py-1 ');
  });

  it('under compact, a thread with usage shows the rail for its cost even when idle; one without does not', async () => {
    setCompactLayoutForTest(true);
    const pane = await buildPane(makeThread());
    setBindingMock('GetUsageStats', async () => [new UsageBucket({
      bucket: '', inputTokens: 10, outputTokens: 5, cacheReadInputTokens: 0,
      cacheCreationInputTokens: 0, reasoningOutputTokens: 0, costUsd: 0.01, turnCount: 1, unpricedRows: 0,
    })]);
    const withSpend = render(ActivityRailHost, { props: { pane } });
    expect(await withSpend.findByTestId('activity-rail')).toBeInTheDocument();
    withSpend.unmount();

    const fresh = await buildPane(makeThread({ id: 'fresh-thread' }));
    setBindingMock('GetUsageStats', async () => []);
    const { queryByTestId } = render(ActivityRailHost, { props: { pane: fresh } });
    await tick();
    await tick();
    expect(queryByTestId('activity-rail')).toBeNull();
  });

  it('input-requested chip stays shrink-0 alongside todos', async () => {
    // Working and input-requested are mutually exclusive, so the narrow-pane
    // squeeze with a pending input is chip + todos: the chip must hold its
    // width while the todos toggle absorbs the deficit.
    const pane = await buildPane();
    pane.setLiveTodo([{ step: 'in flight', status: 'inProgress' }]);
    const { findByTestId } = render(ActivityRailHost, {
      props: { pane, inputRequest: userInputRequest() },
    });
    await tick();
    const chip = await findByTestId('activity-rail-input-toggle');
    expect(chip.classList.contains('shrink-0')).toBe(true);
    expect((await findByTestId('activity-rail-todos-toggle')).classList.contains('shrink-0')).toBe(false);
  });

  it('auto-hides the Todos segment after every step completes', async () => {
    vi.useFakeTimers();
    const pane = await buildPane();
    pane.setLiveTodo([
      { step: 'a', status: 'completed' },
      { step: 'b', status: 'completed' },
    ]);

    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    expect(await findByTestId('activity-rail-todos-toggle')).toBeInTheDocument();

    vi.advanceTimersByTime(LIVE_TODO_AUTOHIDE_MS - 1);
    await tick();
    expect(queryByTestId('activity-rail-todos-toggle')).not.toBeNull();

    vi.advanceTimersByTime(2);
    await tick();
    expect(queryByTestId('activity-rail-todos-toggle')).toBeNull();
  });

  it('per-thread Background expansion state survives a thread switch', async () => {
    const launchA = backgroundLaunch({ id: 'a', threadId: 'thread-A' });
    const threadA = makeThread({ id: 'thread-A' });
    const threadB = makeThread({ id: 'thread-B' });
    setBindingMock('SwitchThread', async (id: unknown) => (id === 'thread-B' ? threadB : threadA));
    setBindingMock('ListLiveBackgroundTasks', async (id: unknown) => (id === 'thread-A' ? [launchA] : []));

    const pane = await buildPane(threadA);
    pane.upsertItem(launchA);

    const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();

    await fireEvent.click(await findByTestId('activity-rail-background-toggle'));
    await tick();
    expect(queryByTestId('activity-rail-background-body')).not.toBeNull();

    // Switch to thread B (no background tasks). Whole rail collapses.
    await pane.switchThread(threadB);
    await tick();
    await tick();
    expect(queryByTestId('activity-rail')).toBeNull();

    // Back to A — rail re-renders and Background body remembered as open.
    await pane.switchThread(threadA);
    pane.upsertItem(launchA);
    await tick();
    await tick();
    expect(queryByTestId('activity-rail-background-body')).not.toBeNull();
  });

  it('renders a per-row Stop button and dispatches StopClaudeTask with the resolved task_id', async () => {
    const launch = backgroundLaunch({
      id: 'launch-with-id',
      meta: JSON.stringify({ task_id: 'tsk-99' }),
    });
    setBindingMock('ListLiveBackgroundTasks', async () => [launch]);
    const calls: unknown[][] = [];
    setBindingMock('StopClaudeTask', async (...args: unknown[]) => {
      calls.push(args);
      return true;
    });

    const pane = await buildPane();
    pane.upsertItem(launch);
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-background-toggle'));
    await tick();
    await fireEvent.click(await findByTestId('background-task-tray-row-stop'));
    await tick();

    expect(calls).toEqual([[pane.thread!.id, 'tsk-99']]);
    expect(getToasts()).toEqual([]);
  });

  it('says so when a per-row Stop finds the task already ended', async () => {
    const launch = backgroundLaunch({ id: 'ended-launch', meta: JSON.stringify({ task_id: 'tsk-ended' }) });
    setBindingMock('ListLiveBackgroundTasks', async () => [launch]);
    setBindingMock('StopClaudeTask', async () => false);

    const pane = await buildPane();
    pane.upsertItem(launch);
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-background-toggle'));
    await tick();
    await fireEvent.click(await findByTestId('background-task-tray-row-stop'));
    await tick();
    await tick();

    expect(getToasts().map((toast) => [toast.type, toast.message])).toEqual([['info', 'That task had already ended.']]);
  });

  it('Stop All on a Claude thread is one StopBackgroundTasks call naming each stoppable launch', async () => {
    const a = backgroundLaunch({ id: 'a', meta: JSON.stringify({ task_id: 'tsk-A' }) });
    const b = backgroundLaunch({ id: 'b', meta: JSON.stringify({ task_id: 'tsk-B' }) });
    const unnamed = backgroundLaunch({ id: 'no-task-id' });
    setBindingMock('ListLiveBackgroundTasks', async () => [a, b, unnamed]);
    let perTask = 0;
    setBindingMock('StopClaudeTask', async () => { perTask++; return true; });
    const calls: unknown[][] = [];
    setBindingMock('StopBackgroundTasks', async (...args: unknown[]) => {
      calls.push(args);
      return (args[1] as string[]).map((launchItemId) => ({ launchItemId, outcome: 'stopping' }));
    });

    const pane = await buildPane();
    pane.upsertItem(a);
    pane.upsertItem(b);
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-background-toggle'));
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-background-stop-all'));
    await tick();

    expect(calls).toHaveLength(1);
    expect(calls[0][0]).toBe(pane.thread!.id);
    expect([...(calls[0][1] as string[])].sort()).toEqual(['a', 'b']);
    expect(perTask).toBe(0);
  });

  it('Stop All on a Codex thread names a terminal with no process id and never calls StopClaudeTask', async () => {
    const exec = backgroundLaunch({
      id: 'exec',
      summary: 'exec_command',
      toolName: 'exec_command',
      payloadKind: 'command_output',
      meta: JSON.stringify({ source: 'unifiedExecStartup' }),
    });
    setBindingMock('ListLiveBackgroundTasks', async () => [exec]);
    let claudeCalls = 0;
    const codexCalls: unknown[][] = [];
    setBindingMock('StopClaudeTask', async () => { claudeCalls++; return true; });
    setBindingMock('StopBackgroundTasks', async (...args: unknown[]) => {
      codexCalls.push(args);
      return [{ launchItemId: 'exec', outcome: 'stopping' }];
    });

    const pane = await buildPane(makeThread({ provider: 'codex' }));
    pane.upsertItem(exec);
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-background-toggle'));
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-background-stop-all'));
    await tick();

    expect(codexCalls).toEqual([[pane.thread!.id, ['exec']]]);
    expect(claudeCalls).toBe(0);
  });

  // --- Codex per-row stop (thread/backgroundTerminals/terminate) ---
  //
  // Parity with the Claude per-row stop above: the same tray button, on
  // the same rows, over a different primitive. The id namespace differs
  // (PTY process id, not task id) and so does the binding, so these
  // tests pin that the process_id reaches the right RPC and that no
  // Claude call is made on a Codex thread.

  function codexBackgroundLaunch(overrides = {}) {
    return backgroundLaunch({
      id: 'codex-exec',
      summary: 'exec_command',
      toolName: 'exec_command',
      payloadKind: 'command_output',
      meta: JSON.stringify({ source: 'unifiedExecStartup', process_id: '1734029' }),
      ...overrides,
    });
  }

  async function openCodexBackgroundTray(launch: ReturnType<typeof codexBackgroundLaunch>) {
    setBindingMock('ListLiveBackgroundTasks', async () => [launch]);
    const pane = await buildPane(makeThread({ provider: 'codex' }));
    pane.upsertItem(launch);
    const view = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();
    await fireEvent.click(await view.findByTestId('activity-rail-background-toggle'));
    await tick();
    return { pane, ...view };
  }

  it('renders a per-row Stop on a Codex background terminal and dispatches TerminateCodexBackgroundTerminal with the process_id', async () => {
    const calls: unknown[][] = [];
    setBindingMock('TerminateCodexBackgroundTerminal', async (...args: unknown[]) => {
      calls.push(args);
      return true;
    });
    let claudeCalls = 0;
    setBindingMock('StopClaudeTask', async () => { claudeCalls++; return true; });

    const { pane, findByTestId } = await openCodexBackgroundTray(codexBackgroundLaunch());
    await fireEvent.click(await findByTestId('background-task-tray-row-stop'));
    await tick();

    expect(calls).toEqual([[pane.thread!.id, '1734029']]);
    expect(claudeCalls).toBe(0);
  });

  it('renders no per-row Stop for a Codex background row the wire has not named a process for', async () => {
    // Stop-all still names the row (the backend resolves its process), but
    // a per-row button would have nothing to terminate.
    let terminateCalls = 0;
    setBindingMock('TerminateCodexBackgroundTerminal', async () => { terminateCalls++; return true; });

    const { findByTestId, queryByTestId } = await openCodexBackgroundTray(
      codexBackgroundLaunch({ meta: JSON.stringify({ source: 'unifiedExecStartup' }) }),
    );

    expect(await findByTestId('background-task-tray-row')).toBeInTheDocument();
    expect(queryByTestId('background-task-tray-row-stop')).toBeNull();
    expect(await findByTestId('activity-rail-background-stop-all')).toBeInTheDocument();
    expect(terminateCalls).toBe(0);
  });

  // `terminated:false` means the kill matched no process or was not
  // confirmed, so no item/completed follows and the row will not change on
  // its own. A silent no-op would read as a broken button.
  it.each([
    {
      name: 'surfaces terminated:false as state instead of swallowing it',
      terminate: async () => false,
      toasts: [{ type: 'info', message: 'Codex could not confirm that the terminal stopped.' }],
    },
    {
      name: 'stays quiet when the terminate actually killed something',
      terminate: async () => true,
      toasts: [],
    },
    {
      name: 'surfaces a failed Codex terminate as an error toast carrying the backend message',
      terminate: async () => {
        throw new Error('codex: thread/backgroundTerminals/terminate 1734029: thread not found');
      },
      toasts: [{ type: 'error', message: expect.stringContaining('thread not found') }],
    },
  ])('$name', async ({ terminate, toasts }) => {
    const terminateCall = setBindingMock('TerminateCodexBackgroundTerminal', terminate);

    const { findByTestId } = await openCodexBackgroundTray(codexBackgroundLaunch());
    const before = getToasts().length;
    await fireEvent.click(await findByTestId('background-task-tray-row-stop'));
    await tick();

    expect(terminateCall).toHaveBeenCalledTimes(1);
    expect(getToasts().slice(before)).toEqual(toasts.map((t) => expect.objectContaining(t)));
  });

  it('stops active Codex subagents by launch id from the row and Stop All', async () => {
    const spawn = backgroundLaunch({
      id: 'spawn-agent',
      summary: 'spawn_agent: worker',
      toolName: 'collab_agent',
      payloadKind: undefined,
      payloadId: undefined,
      payloadMeta: '',
      meta: JSON.stringify({
        input: {
          tool: 'spawn_agent',
          receiverThreadIds: ['child-1'],
          newAgentNickname: 'worker',
        },
      }),
    });
    setBindingMock('ListLiveBackgroundTasks', async () => [spawn]);
    const stopAllCalls: unknown[][] = [];
    setBindingMock('StopBackgroundTasks', async (...args: unknown[]) => {
      stopAllCalls.push(args);
      return [{ launchItemId: 'spawn-agent', outcome: 'stopping' }];
    });
    const subagentCalls: unknown[][] = [];
    setBindingMock('StopCodexSubagent', async (...args: unknown[]) => {
      subagentCalls.push(args);
      return true;
    });

    const pane = await buildPane(makeThread({ provider: 'codex' }));
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();

    expect(await findByTestId('activity-rail-background-toggle')).toBeInTheDocument();
    expect((await findByTestId('activity-rail-background-count')).textContent?.trim()).toBe('1');

    await fireEvent.click(await findByTestId('activity-rail-background-toggle'));
    await tick();

    expect(await findByTestId('background-task-tray-row')).toBeInTheDocument();
    await fireEvent.click(await findByTestId('background-task-tray-row-stop'));
    await tick();
    expect(subagentCalls).toEqual([[pane.thread!.id, 'spawn-agent']]);
    await fireEvent.click(await findByTestId('activity-rail-background-stop-all'));
    await tick();
    expect(subagentCalls).toEqual([[pane.thread!.id, 'spawn-agent']]);
    expect(stopAllCalls).toEqual([[pane.thread!.id, ['spawn-agent']]]);
  });

  it('Stop All names Codex terminals and subagents in one call', async () => {
    const spawn = backgroundLaunch({
      id: 'spawn-mixed',
      summary: 'spawn_agent: worker',
      toolName: 'collab_agent',
      payloadKind: undefined,
      payloadId: undefined,
      payloadMeta: '',
      meta: JSON.stringify({
        input: { tool: 'spawn_agent', receiverThreadIds: ['child-1'] },
      }),
    });
    const terminal = codexBackgroundLaunch({ id: 'terminal-mixed' });
    setBindingMock('ListLiveBackgroundTasks', async () => [spawn, terminal]);
    const subagentCalls: unknown[][] = [];
    const stopAllCalls: unknown[][] = [];
    let terminateCalls = 0;
    setBindingMock('StopCodexSubagent', async (...args: unknown[]) => {
      subagentCalls.push(args);
      return true;
    });
    setBindingMock('StopBackgroundTasks', async (...args: unknown[]) => {
      stopAllCalls.push(args);
      return (args[1] as string[]).map((launchItemId) => ({ launchItemId, outcome: 'stopping' }));
    });
    setBindingMock('TerminateCodexBackgroundTerminal', async () => {
      terminateCalls++;
      return true;
    });

    const pane = await buildPane(makeThread({ provider: 'codex' }));
    const { findByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();
    await fireEvent.click(await findByTestId('activity-rail-background-toggle'));
    await fireEvent.click(await findByTestId('activity-rail-background-stop-all'));
    await tick();

    expect(stopAllCalls).toHaveLength(1);
    expect([...(stopAllCalls[0][1] as string[])].sort()).toEqual(['spawn-mixed', 'terminal-mixed']);
    expect(subagentCalls).toEqual([]);
    expect(terminateCalls).toBe(0);
  });

  it('upserts that are neither background nor a completion do not re-fetch the tray', async () => {
    let fetches = 0;
    const launch = backgroundLaunch();
    setBindingMock('ListLiveBackgroundTasks', async () => {
      fetches++;
      return [launch];
    });
    const pane = await buildPane();
    pane.upsertItem(launch);
    render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();
    const baseline = fetches;

    // A non-background, non-completion upsert (regular assistant text).
    pane.upsertItem(
      makeItem({ id: 'plain', kind: 'assistant_text', role: 'assistant', summary: 'hi' }),
    );
    // Nudge the debounce window with a microtask + tick; the listener
    // ignores this upsert before the debounce starts.
    await Promise.resolve();
    await tick();
    expect(fetches).toBe(baseline);
  });

  // The production defect the refresh scheduler replaced (2026-08-29): the
  // pill read 10 while the truth was 3-4. Background upserts arrive per wire
  // round, so while any pane streams the gaps between them stay under the
  // coalescing delay — and a TRAILING debounce restarts its timer on every
  // one, so the refetch that would have corrected the count never ran at all.
  // The count here must converge while the stream is still going, not after
  // it stops. A Codex thread's tray reads the list on its background
  // upserts (a Claude thread's applies deltas instead).
  it('corrects the Background count under an unbroken upsert stream', async () => {
    vi.useFakeTimers();
    let live = [
      backgroundLaunch({ id: 'bg-1' }),
      backgroundLaunch({ id: 'bg-2' }),
      backgroundLaunch({ id: 'bg-3' }),
    ];
    setBindingMock('ListLiveBackgroundTasks', async () => live);
    const pane = await buildPane(makeThread({ provider: 'codex' }));

    const { getByTestId } = render(ActivityRailHost, { props: { pane } });
    await vi.advanceTimersByTimeAsync(0);
    await tick();
    expect(getByTestId('activity-rail-background-count').textContent?.trim()).toBe('3');

    // Two of the three finish, and the stream never pauses: a background
    // upsert every 60ms — inside the 100ms coalescing delay — from here on.
    live = [backgroundLaunch({ id: 'bg-1' })];
    for (let i = 0; i < 10; i += 1) {
      applyItemStreamEvent({
        action: 'upsert',
        threadId: pane.threadId!,
        item: backgroundLaunch({ id: `bg-stream-${i}`, itemIndex: i + 1 }),
      });
      flushItemEventQueue();
      await vi.advanceTimersByTimeAsync(60);
      await tick();
    }

    // 600ms of unbroken stream, and the pill agrees with the backend.
    expect(getByTestId('activity-rail-background-count').textContent?.trim()).toBe('1');
  });

  // The tray reads no child rows: a Codex agent's activity line is the
  // latest-tool decoration the list read serves on its launch row, which the
  // backend asks the tray to read again on each of the agent's direct tool
  // calls (activityRailBackground.svelte.ts).
  it('shows a Codex agent’s latest tool from the nudged list read, not from child pushes', async () => {
    vi.useFakeTimers();
    let fetches = 0;
    const spawnMeta = (summary: string, itemIndex: number) => JSON.stringify({
      input: { tool: 'spawn_agent' },
      [TRAY_LATEST_TOOL_META.summary]: summary,
      [TRAY_LATEST_TOOL_META.turnIndex]: 0,
      [TRAY_LATEST_TOOL_META.itemIndex]: itemIndex,
    });
    let launch = backgroundLaunch({
      id: 'spawn-agent',
      summary: 'spawn agent',
      toolName: 'collab_agent',
      payloadKind: undefined,
      payloadId: undefined,
      payloadMeta: undefined,
      meta: spawnMeta('Bash: pnpm test', 1),
    });
    setBindingMock('ListLiveBackgroundTasks', async () => {
      fetches++;
      return [launch];
    });
    const pane = await buildPane(makeThread({ provider: 'codex' }));
    const { getByTestId } = render(ActivityRailHost, { props: { pane } });
    await tick();
    await tick();
    await fireEvent.click(getByTestId('activity-rail-background-toggle'));
    await tick();
    expect(getByTestId('background-task-tray-row-activity').textContent).toContain('Bash: pnpm test');
    const baseline = fetches;

    // A child tool call pushed to the thread neither projects onto the row
    // nor reads the list.
    const newerTool = makeItem({
      id: 'child-tool-newer',
      threadId: pane.threadId!,
      kind: 'tool_call',
      role: 'assistant',
      parentId: 'spawn-agent',
      toolName: 'Read',
      summary: 'Read: newest.ts',
      itemIndex: 2,
    });
    applyItemStreamEvent({ action: 'upsert', threadId: pane.threadId!, item: newerTool });
    flushItemEventQueue();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(getByTestId('background-task-tray-row-activity').textContent).toContain('Bash: pnpm test');
    expect(fetches).toBe(baseline);

    // The backend's tray frame re-reads the list, whose row carries the tool.
    launch = { ...launch, meta: spawnMeta('Read: newest.ts', 2) };
    applyBackgroundTrayEvent({ threadId: pane.threadId!, refresh: true });
    await vi.advanceTimersByTimeAsync(1_000);
    expect(fetches).toBe(baseline + 1);
    expect(getByTestId('background-task-tray-row-activity').textContent).toContain('Read: newest.ts');
  });

  function userInputRequest(): UserInputRequest {
    return {
      requestId: 'req-input-1',
      threadId: 'thread-1',
      toolName: 'request_user_input',
      title: 'Input',
      questions: [{ id: 'q', header: 'Q', question: 'Pick', options: [{ label: 'A', description: '' }] }],
    };
  }

  it('renders the input-requested chip and toggles via onToggleInput', async () => {
    const pane = await buildPane();
    const onToggleInput = vi.fn();
    const { getByTestId, rerender } = render(ActivityRailHost, {
      props: { pane, inputRequest: userInputRequest(), inputCollapsed: false, onToggleInput },
    });
    await tick();

    const chip = getByTestId('activity-rail-input-toggle');
    expect(chip.getAttribute('aria-expanded')).toBe('true');

    await fireEvent.click(chip);
    expect(onToggleInput).toHaveBeenCalledTimes(1);

    await rerender({ pane, inputRequest: userInputRequest(), inputCollapsed: true, onToggleInput });
    expect(getByTestId('activity-rail-input-toggle').getAttribute('aria-expanded')).toBe('false');
  });

  it('hides the working segment while an input request is pending', async () => {
    const pane = await buildPane();
    pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
    const { getByTestId, queryByTestId } = render(ActivityRailHost, {
      props: { pane, inputRequest: userInputRequest() },
    });
    await tick();

    expect(getByTestId('activity-rail-input-toggle')).toBeTruthy();
    expect(queryByTestId('activity-rail-working')).toBeNull();
    expect(queryByTestId('activity-rail-hairline')).toBeNull();
  });

  describe('working labels + sprites', () => {
    it('shows one built-in label per turn by default (labels default on)', async () => {
      const pane = await buildPane();
      pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
      const { findByTestId } = render(ActivityRailHost, { props: { pane } });
      await tick();
      const working = await findByTestId('activity-rail-working');
      const label = working.textContent ?? '';
      expect(label).not.toContain('Working');
      expect(BUILTIN_WORKING_LABELS.some((entry) => label.includes(entry))).toBe(true);
    });

    it('falls back to the plain Working label when labels are off', async () => {
      getSettings().spinnerVerbsEnabled = false;
      const pane = await buildPane();
      pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
      const { findByTestId } = render(ActivityRailHost, { props: { pane } });
      await tick();
      expect((await findByTestId('activity-rail-working')).textContent).toContain('Working');
    });

    it('draws only custom labels when built-ins are disabled', async () => {
      getSettings().spinnerCustomVerbs = ['Vibing'];
      getSettings().spinnerBuiltinVerbsDisabled = true;
      const pane = await buildPane();
      pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
      const { findByTestId } = render(ActivityRailHost, { props: { pane } });
      await tick();
      expect((await findByTestId('activity-rail-working')).textContent).toContain('Vibing');
    });

    it('the compacting label beats the working label', async () => {
      const pane = await buildPane();
      pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
      applyCompactingState({ threadId: pane.threadId!, active: true, sinceUnixMs: Date.now() });
      const { findByTestId } = render(ActivityRailHost, { props: { pane } });
      await tick();
      expect((await findByTestId('activity-rail-working')).textContent).toContain('Compacting');
    });

    it('replaces the LED cluster with a sprite when animations are on', async () => {
      setBindingMock('GetSpinnerFiles', async () => ({ dir: '/cfg', sprites: [], warnings: [] }));
      getSettings().spinnerAnimationsEnabled = true;
      const pane = await buildPane();
      pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
      const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
      await tick();
      const slot = await findByTestId('activity-rail-sprite');
      expect(slot.querySelector('.working-sprite')).not.toBeNull();
      expect(queryByTestId('activity-rail-working-leds')).toBeNull();
    });

    it('keeps the LED cluster when animations are on but every sprite is unchecked', async () => {
      setBindingMock('GetSpinnerFiles', async () => ({ dir: '/cfg', sprites: [], warnings: [] }));
      getSettings().spinnerAnimationsEnabled = true;
      getSettings().spinnerDisabledAnimations = BUILTIN_SPRITES.map((sprite) => sprite.id);
      getSettings().spinnerCompactionAnimation = 'none';
      const pane = await buildPane();
      pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
      const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
      await tick();
      expect(await findByTestId('activity-rail-working-leds')).toBeInTheDocument();
      expect(queryByTestId('activity-rail-sprite')).toBeNull();
    });

    it('shows the default compaction sprite while compacting, even unchecked from the pool', async () => {
      setBindingMock('GetSpinnerFiles', async () => ({ dir: '/cfg', sprites: [], warnings: [] }));
      const settings = getSettings();
      settings.spinnerAnimationsEnabled = true;
      settings.spinnerDisabledAnimations = [
        'nyan-cat',
        'party-parrot-classic',
        'crt-bot-typing',
        'crt-bot-coffee',
        'crt-bot-compact',
      ];
      const pane = await buildPane();
      pane.setActiveTurn({ turnId: 't1', turnIndex: 0, startedAt: Date.now() - 3_000 });
      applyCompactingState({ threadId: pane.threadId!, active: true, sinceUnixMs: Date.now() });
      const { findByTestId } = render(ActivityRailHost, { props: { pane } });
      await tick();
      const slot = await findByTestId('activity-rail-sprite');
      expect(slot.querySelector('.working-sprite')?.getAttribute('data-sprite-id')).toBe('crt-bot-compact');
    });
  });

  describe('compact telemetry visibility', () => {
    it('keeps the compact rail hidden on an empty draft with only a 0% context meter', async () => {
      setCompactLayoutForTest(true);
      setBindingMock('GetUsageStats', async () => []);
      const pane = await buildPane(makeThread({ provider: 'claude' }), []);
      pane.setContextWindow({ usedTokens: 0, maxTokens: 1_000_000, usedPercentage: 0 });
      const { queryByTestId } = render(ActivityRailHost, { props: { pane } });
      await tick();
      expect(queryByTestId('activity-rail')).toBeNull();
    });

    it('opens the compact rail with the inline context ring and lean usage trigger (rate limits in popover)', async () => {
      setCompactLayoutForTest(true);
      setBindingMock('GetUsageStats', async () => []);
      setProviderRateLimits({
        provider: 'claude',
        updatedAt: 1,
        limits: [{ limitId: 'session', limitName: '', windowMins: 300, usedPercent: 30, resetsAt: 0 }],
      });
      const pane = await buildPane(
        makeThread({ provider: 'claude' }),
        [makeItem({ kind: 'user_text', role: 'user', turnIndex: 1 })],
      );
      pane.setContextWindow({ usedTokens: 150_000, maxTokens: 1_000_000, usedPercentage: 15 });
      const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
      await tick();
      expect(await findByTestId('activity-rail')).toBeInTheDocument();
      expect(await findByTestId('composer-context-meter')).toBeInTheDocument();
      expect(queryByTestId('composer-rate-limit-5h')).toBeNull();
      const trigger = await findByTestId('usage-chip-trigger');
      expect(trigger.getAttribute('aria-label')).toBe('Usage and limits');
      await fireEvent.click(trigger);
      expect(await findByTestId('usage-chip-limit-5h')).toHaveTextContent('30%');
    });

    it('hides the compact rail when tokens and cost toggles are off and no meters or work are active', async () => {
      setCompactLayoutForTest(true);
      const pane = await buildPane(makeThread({ provider: 'claude' }), []);
      setBindingMock('GetUsageStats', async () => [
        new UsageBucket({
          bucket: '',
          inputTokens: 1000,
          outputTokens: 500,
          costUsd: 0.42,
          turnCount: 1,
        }),
      ]);
      const { findByTestId, queryByTestId } = render(ActivityRailHost, { props: { pane } });
      expect(await findByTestId('activity-rail')).toBeInTheDocument();

      setBindingMock('GetSettings', async () =>
        makeSettings({ composerShowUsageTokens: false, composerShowUsageCost: false }),
      );
      await loadSettingsFixture();
      await tick();
      expect(queryByTestId('activity-rail')).toBeNull();
    });
  });
});
