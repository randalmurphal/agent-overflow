import { describe, expect, it } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';

import UsageChip from './UsageChip.svelte';
import { applyUsageEvent } from '../../stores/eventsProvider';
import { buildPane, makeItem, makeThread } from '../../../test/helpers/chat';
import { setProviderRateLimits } from '../../stores/rateLimitsInfo.svelte';
import { resetBindingMocks, setBindingMock, getBindingMock } from '../../../test/mocks/bindings-app';
import { UsageBucket } from '../../stores/bindings';
import { bumpUsageRefresh } from '../../stores/usageRefresh.svelte';
import { loadSettingsFixture } from '../../../test/helpers/settingsFixture';
import { makeSettings } from '../../../test/helpers/settings';

function lifetimeBucket(overrides: Partial<UsageBucket> = {}): UsageBucket {
  return new UsageBucket({
    bucket: '',
    inputTokens: 1000,
    outputTokens: 500,
    cacheReadInputTokens: 200,
    cacheCreationInputTokens: 50,
    reasoningOutputTokens: 0,
    costUsd: 0.32,
    turnCount: 3,
    unpricedRows: 0,
    ...overrides,
  });
}

function modelBucket(overrides: Partial<UsageBucket> = {}): UsageBucket {
  return new UsageBucket({
    bucket: 'claude-sonnet-4-6',
    inputTokens: 1000,
    outputTokens: 500,
    cacheReadInputTokens: 0,
    cacheCreationInputTokens: 0,
    reasoningOutputTokens: 0,
    costUsd: 0.32,
    turnCount: 3,
    unpricedRows: 0,
    ...overrides,
  });
}

describe('<UsageChip>', () => {

  it('renders nothing when the thread has no usage yet', async () => {
    const pane = await buildPane(makeThread());
    // installPaneMocks already defaults GetUsageStats to an empty bucket
    // list; keep it explicit here so the intent of the test reads clearly.
    setBindingMock('GetUsageStats', async () => []);
    const { queryByTestId } = render(UsageChip, { props: { pane } });

    await waitFor(() => {
      expect(getBindingMock('GetUsageStats')).toHaveBeenCalled();
    });
    expect(queryByTestId('usage-chip-trigger')).toBeNull();
  });

  it('renders tokens and cost after the lifetime bucket loads', async () => {
    const pane = await buildPane(makeThread());
    setBindingMock('GetUsageStats', async () => [lifetimeBucket()]);
    const { findByTestId } = render(UsageChip, { props: { pane } });

    const trigger = await findByTestId('usage-chip-trigger');
    // Output tokens ONLY (500), not in+out (1500) — input re-bills the
    // growing context every turn and drowns out what the thread
    // actually produced. costUsd 0.32 -> "$0.32".
    expect(trigger.textContent?.trim()).toBe('500 · $0.32');
    expect(trigger.title).toBe('');
  });

  it('keeps rail usage to tokens and exposes total cost on tap', async () => {
    const pane = await buildPane(makeThread());
    setBindingMock('GetUsageStats', async () => [lifetimeBucket({ costUsd: 1.2, unpricedRows: 2 })]);
    const { findByTestId, getByTestId, rerender } = render(UsageChip, { props: { pane, variant: 'rail' } });
    const trigger = await findByTestId('usage-chip-trigger');
    expect(trigger.textContent?.trim()).toBe('500');
    await fireEvent.click(trigger);
    expect(getByTestId('usage-chip-cost')).toHaveTextContent('≥$1.20');
    await fireEvent.click(trigger);
    await rerender({ variant: 'strip' });
    expect(trigger.textContent?.trim()).toBe('500 · ≥$1.20');
    await rerender({ variant: 'rail' });
    expect(trigger.textContent?.trim()).toBe('500');

    // When tokens are hidden on the compact rail, cost surfaces as fallback.
    setBindingMock('GetSettings', async () => makeSettings({ composerShowUsageTokens: false }));
    await loadSettingsFixture();
    await waitFor(() => expect(trigger.textContent?.trim()).toBe('≥$1.20'));
  });

  it('clears usage on thread changes and shows only refresh errors as the chip title', async () => {
    const pane = await buildPane(makeThread({ id: 'with-usage' }));
    const empty = await buildPane(makeThread({ id: 'without-usage' }), [], 'empty');
    let bucket = lifetimeBucket({ pendingRows: 1, costSource: 'provider-estimate' });
    const read = setBindingMock('GetUsageStats', async (query: unknown) =>
      (query as { threadId?: string }).threadId === 'with-usage' ? [bucket] : []);
    const { findByTestId, queryByTestId, rerender } = render(UsageChip, { props: { pane } });
    let trigger = await findByTestId('usage-chip-trigger');
    expect(trigger.title).toBe('');

    applyUsageEvent({ action: 'progress', threadId: pane.threadId!, error: 'Reported usage could not be saved.' });
    await waitFor(() => expect(trigger.title).toBe('Reported usage could not be saved.'));

    await rerender({ pane: empty });
    await waitFor(() => {
      expect(read).toHaveBeenCalledWith(expect.objectContaining({ threadId: 'without-usage' }));
      expect(queryByTestId('usage-chip-trigger')).toBeNull();
    });

    bucket = lifetimeBucket({ pendingRows: 0, costSource: 'provider-estimate', outputTokens: 900 });
    await rerender({ pane });
    trigger = await findByTestId('usage-chip-trigger');
    expect(trigger.textContent).toContain('900');
    expect(trigger.title).toBe('');

    bucket = lifetimeBucket({ outputTokens: 1000 });
    bumpUsageRefresh(pane.threadId!);
    await waitFor(() => expect(trigger.textContent).toContain('1.0k'));
    expect(trigger.title).toBe('');
  });

  it.each([
    { case: 'suppresses the cost when costUsd is 0', costUsd: 0, text: '500' },
    { case: 'shows the ≥ lower-bound marker when cost is nonzero', costUsd: 1.2, text: '500 · ≥$1.20' },
  ])('$case and some rows are unpriced', async ({ costUsd, text }) => {
    const pane = await buildPane(makeThread());
    setBindingMock('GetUsageStats', async () => [lifetimeBucket({ costUsd, unpricedRows: 2 })]);
    const { findByTestId } = render(UsageChip, { props: { pane } });

    const trigger = await findByTestId('usage-chip-trigger');
    expect(trigger.textContent?.trim()).toBe(text);
  });

  it('does not refetch the lifetime bucket when a DIFFERENT thread bumps', async () => {
    const pane = await buildPane(makeThread());
    const getUsageStats = setBindingMock('GetUsageStats', async () => [lifetimeBucket()]);
    render(UsageChip, { props: { pane } });

    await waitFor(() => {
      expect(getUsageStats).toHaveBeenCalledTimes(1);
    });

    bumpUsageRefresh('some-other-thread');

    // Give any (unwanted) refetch a chance to land before asserting it
    // didn't.
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(getUsageStats).toHaveBeenCalledTimes(1);

    bumpUsageRefresh(pane.threadId!);

    await waitFor(() => {
      expect(getUsageStats).toHaveBeenCalledTimes(2);
    });
  });

  it('shows the token split and lazily fetches per-model rows on first open', async () => {
    const pane = await buildPane(makeThread());
    const getUsageStats = setBindingMock('GetUsageStats', async (query: unknown) => {
      const q = query as { groupBy?: string };
      if (q.groupBy === 'model') return [modelBucket()];
      return [lifetimeBucket()];
    });
    const { findByTestId, getByText } = render(UsageChip, { props: { pane } });

    const trigger = await findByTestId('usage-chip-trigger');
    // Only the lifetime query has run before the popover opens.
    expect(getUsageStats).toHaveBeenCalledTimes(1);

    await fireEvent.click(trigger);

    const popover = await findByTestId('usage-chip-popover');
    expect(popover).toBeInTheDocument();
    // Token split rows, right-aligned via formatTokens.
    expect(getByText('Input')).toBeInTheDocument();
    expect(getByText('1.0k')).toBeInTheDocument(); // Input tokens
    expect(getByText('Output')).toBeInTheDocument();
    expect(getByText('500')).toBeInTheDocument(); // Output tokens
    expect(getByText('Cache read')).toBeInTheDocument();
    expect(getByText('Cache write')).toBeInTheDocument();

    // Per-model row lazily fetched on first open, rendered with the
    // picker-style display name (raw slug survives in the title attr).
    await waitFor(() => {
      expect(getUsageStats).toHaveBeenCalledTimes(2);
    });
    const modelRow = getByText('Sonnet 4.6');
    expect(modelRow).toBeInTheDocument();
    expect(modelRow.getAttribute('title')).toBe('claude-sonnet-4-6');

    // Turn count line.
    expect(getByText('3 turns')).toBeInTheDocument();
  });

  it('does not include a Reasoning row when reasoningOutputTokens is 0', async () => {
    const pane = await buildPane(makeThread());
    setBindingMock('GetUsageStats', async (query: unknown) => {
      const q = query as { groupBy?: string };
      if (q.groupBy === 'model') return [];
      return [lifetimeBucket({ reasoningOutputTokens: 0 })];
    });
    const { findByTestId, queryByText } = render(UsageChip, { props: { pane } });

    await fireEvent.click(await findByTestId('usage-chip-trigger'));
    await findByTestId('usage-chip-popover');
    expect(queryByText('Reasoning')).toBeNull();
  });

  it('marks a per-model row cost with the ≥ lower-bound marker when that model has unpriced rows', async () => {
    const pane = await buildPane(makeThread());
    setBindingMock('GetUsageStats', async (query: unknown) => {
      const q = query as { groupBy?: string };
      if (q.groupBy === 'model') return [modelBucket({ costUsd: 0.5, unpricedRows: 1 })];
      return [lifetimeBucket()];
    });
    const { findByTestId } = render(UsageChip, { props: { pane } });

    await fireEvent.click(await findByTestId('usage-chip-trigger'));
    const popover = await findByTestId('usage-chip-popover');
    await waitFor(() => {
      expect(popover.textContent).toContain('≥$0.50');
    });
  });
});

it('refreshes the chip and open model breakdown on reported progress without clearing context', async () => {
  const pane = await buildPane(makeThread());
  let output = 500;
  let pending = 1;
  setBindingMock('GetUsageStats', async (query: unknown) => {
    const values = { outputTokens: output, pendingRows: pending, unpricedRows: pending };
    return [(query as { groupBy?: string }).groupBy === 'model' ? modelBucket(values) : lifetimeBucket(values)];
  });
  const { findByTestId, getByTestId, getByText } = render(UsageChip, { props: { pane } });
  const trigger = await findByTestId('usage-chip-trigger');
  await fireEvent.click(trigger);
  await waitFor(() => expect(getByText('Sonnet 4.6').parentElement?.textContent).toContain('500'));
  expect(getByTestId('usage-chip-popover').textContent).not.toMatch(/pending|billing/i);
  pane.setContextWindow({ usedTokens: 4000, maxTokens: 200000, usedPercentage: 2 });
  const contextBefore = pane.contextWindow;
  output = 900;
  pending = 0;
  applyUsageEvent({ action: 'progress', threadId: pane.threadId! });
  await waitFor(() => {
    expect(trigger.textContent).toContain('900');
    expect(getByText('Sonnet 4.6').parentElement?.textContent).toContain('900');
  });
  expect(pane.contextWindow).toEqual(contextBefore);
  const modelCalls = getBindingMock('GetUsageStats')!.mock.calls.filter(([q]) => (q as { groupBy?: string }).groupBy === 'model');
  expect(modelCalls.length).toBeGreaterThanOrEqual(2);
});

it('preserves known totals and displays a failed refresh', async () => {
  const pane = await buildPane(makeThread());
  setBindingMock('GetUsageStats', async () => [lifetimeBucket()]);
  const { findByTestId } = render(UsageChip, { props: { pane } });
  const trigger = await findByTestId('usage-chip-trigger');
  setBindingMock('GetUsageStats', async () => { throw new Error('read failed'); });
  bumpUsageRefresh(pane.threadId!);
  await waitFor(() => expect(trigger.title).toContain('could not be refreshed'));
  expect(trigger.textContent).toContain('500');
  applyUsageEvent({ action: 'progress', threadId: pane.threadId!, error: 'Reported usage could not be saved.' });
  await waitFor(() => expect(trigger.title).toBe('Reported usage could not be saved.'));
});

it('labels a Codex thread estimate in the popover', async () => {
  resetBindingMocks();
  const pane = await buildPane(makeThread());
  setBindingMock('GetUsageStats', async (query: unknown) => (query as { groupBy?: string }).groupBy === 'model'
    ? [modelBucket()]
    : [lifetimeBucket({ costSource: 'provider-estimate', costUsd: 1.2 })]);
  const { findByTestId, getByTestId } = render(UsageChip, { props: { pane } });
  const trigger = await findByTestId('usage-chip-trigger');
  expect(trigger.title).toBe('');
  await fireEvent.click(trigger);
  await waitFor(() => expect(getByTestId('usage-chip-cost').textContent).toMatch(/^\s*Estimated cost\s*\$1\.20\s*$/));
  expect(getByTestId('usage-chip-popover').textContent).toContain('est. by Codex');
  expect(getByTestId('usage-chip-popover').textContent).not.toMatch(/billing|standard token rates/i);
});

it('shows rate limits and context inside the compact rail popover (not desktop strip) and offers a Gauge fallback when tokens/cost are hidden', async () => {
  resetBindingMocks();
  setProviderRateLimits({
    provider: 'claude',
    updatedAt: 1,
    limits: [
      { limitId: 'session', limitName: '', windowMins: 300, usedPercent: 42, resetsAt: 0 },
      { limitId: 'weekly_all', limitName: '', windowMins: 10080, usedPercent: 68, resetsAt: 0 },
      { limitId: 'weekly_sonnet', limitName: 'Sonnet', windowMins: 10080, usedPercent: 25, resetsAt: 0 },
    ],
  });
  const pane = await buildPane(
    makeThread({ id: 'thread-rail', provider: 'claude' }),
    [makeItem({ threadId: 'thread-rail', kind: 'user_text', role: 'user', turnIndex: 1 })],
  );
  pane.setContextWindow({ usedTokens: 120_000, maxTokens: 1_000_000, usedPercentage: 12 });
  setBindingMock('GetUsageStats', async (query: unknown) =>
    (query as { groupBy?: string }).groupBy === 'model'
      ? [modelBucket()]
      : [lifetimeBucket({ outputTokens: 45_678, costUsd: 1.5 })],
  );

  // Desktop strip does not duplicate limits/context inside the usage popover.
  const desktop = render(UsageChip, { props: { pane, variant: 'strip' } });
  await fireEvent.click(await desktop.findByTestId('usage-chip-trigger'));
  expect(desktop.queryByTestId('usage-chip-meters')).toBeNull();
  desktop.unmount();

  // Compact rail shows tokens on the chip and surfaces 5h/7d/context inside its popover.
  const rail = render(UsageChip, { props: { pane, variant: 'rail' } });
  const trigger = await rail.findByTestId('usage-chip-trigger');
  await waitFor(() => expect(trigger.textContent?.trim()).toBe('45.7k'));
  await fireEvent.click(trigger);
  const meters = await rail.findByTestId('usage-chip-meters');
  expect(meters.textContent).toContain('42%');
  expect(meters.textContent).toContain('68%');
  expect(meters.textContent).toContain('Sonnet');
  expect(meters.textContent).toContain('25%');
  expect(rail.getByTestId('usage-chip-context').textContent).toContain('12%');
  expect(rail.getByTestId('usage-chip-context').textContent).toContain('120.0k / 1.0M');

  // Hiding tokens and cost leaves the compact Gauge fallback trigger when meters are active.
  setBindingMock('GetSettings', async () =>
    makeSettings({ composerShowUsageTokens: false, composerShowUsageCost: false }),
  );
  await loadSettingsFixture();
  await waitFor(() => expect(trigger.getAttribute('aria-label')).toBe('Usage and limits'));
  expect(trigger.textContent?.trim()).toBe('');
});
