import { describe, expect, it } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';

import ComposerTelemetry from './ComposerTelemetry.svelte';
import {
  resolveComposerMeterTarget,
  usageChipVisible,
} from './composerTelemetry';
import { createThreadPane } from '../../stores/thread.svelte';
import { setProviderAccount } from '../../stores/accountInfo.svelte';
import { setProviderRateLimits } from '../../stores/rateLimitsInfo.svelte';
import { buildPane, makeItem, makeThread } from '../../../test/helpers/chat';
import { loadSettingsFixture } from '../../../test/helpers/settingsFixture';
import { makeSettings } from '../../../test/helpers/settings';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import type { UsageStats } from '../../stores/usageQuery.svelte';
import type { ProviderID } from '../../types/providers';
import type { Settings } from '../../types/settings';

async function applySettings(overrides: Partial<Settings>): Promise<void> {
  setBindingMock('GetSettings', async () => makeSettings(overrides));
  await loadSettingsFixture();
}

async function makeLockedPane(provider: ProviderID = 'claude') {
  return buildPane(
    makeThread({ id: 'thread-1', provider, model: 'claude-opus-4-7' }),
    [makeItem({ kind: 'user_text', role: 'user', turnIndex: 1 })],
  );
}

function makeStats(outputTokens = 156_100, costUsd = 8.85): UsageStats {
  return {
    loading: false,
    unavailable: [],
    pending: [],
    error: null,
    buckets: [
      {
        bucket: 'thread-1',
        inputTokens: 1000,
        outputTokens,
        cacheReadInputTokens: 0,
        cacheCreationInputTokens: 0,
        reasoningOutputTokens: 0,
        costUsd,
        unpricedRows: 0,
        turnCount: 3,
        sessionCount: 1,
        pendingRows: 0,
        costSource: '',
      },
    ],
  };
}

describe('<ComposerTelemetry>', () => {
  it('follows the selected account and provider before the first message', async () => {
    setProviderAccount('claude', { email: 'a@example.com', subscriptionType: 'Max' }, 'a');
    setProviderRateLimits({
      provider: 'claude',
      accountId: 'a',
      updatedAt: 1,
      limits: [
        { limitId: 'five_hour', limitName: '', windowMins: 300, usedPercent: 24, resetsAt: 0 },
        { limitId: 'seven_day', limitName: '', windowMins: 10080, usedPercent: 68, resetsAt: 0 },
      ],
    });
    setProviderRateLimits({
      provider: 'codex',
      updatedAt: 1,
      limits: [{ limitId: 'codex', limitName: '', windowMins: 10080, usedPercent: 32, resetsAt: 0 }],
    });
    const pane = createThreadPane();
    pane.startDraftPlaceholder(
      { id: 'p-1', name: 'p', path: '/tmp', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false },
    );
    const view = render(ComposerTelemetry, { props: { pane, embedded: true } });
    // The placeholder's temporary provider isn't a selection.
    expect(view.queryByTestId('composer-rate-limit-7d')).toBeNull();

    pane.applyDraftPlaceholderDefaults({ provider: 'claude', model: 'claude-opus-4-7' });
    expect(await view.findByLabelText('5-hour limit: 24% used')).toBeInTheDocument();
    expect(view.getByLabelText('7-day limit: 68% used')).toBeInTheDocument();
    await fireEvent.click(view.getByLabelText('Usage and limits'));
    expect(await view.findByTestId('usage-chip-limit-5h')).toHaveTextContent('24%');

    pane.applyDraftPlaceholderDefaults({ provider: 'codex', model: 'gpt-5.4' });
    expect(await view.findByLabelText('7-day limit: 32% used')).toBeInTheDocument();
    expect(view.queryByTestId('composer-rate-limit-5h')).toBeNull();
    expect(view.queryByTestId('usage-chip-limit-5h')).toBeNull();
    expect(view.getByTestId('usage-chip-limit-7d')).toHaveTextContent('32%');

    pane.applyDraftPlaceholderDefaults({ provider: 'claude-tui', model: 'claude-opus-4-7' });
    expect(await view.findByLabelText('7-day limit: 68% used')).toBeInTheDocument();
    setProviderAccount('claude', { email: 'b@example.com', subscriptionType: 'Pro' }, 'b');
    expect(await view.findByLabelText('7-day limit: awaiting first update')).toBeInTheDocument();
    expect(view.getByTestId('usage-chip-limit-7d')).toHaveTextContent('Awaiting update');
    expect(pane.threadId).toBeNull();
  });

  it('keeps account limits on a materialized draft without messages', () => {
    const pane = createThreadPane();
    pane.replaceThread(makeThread({ isDraft: true, provider: 'claude' }));
    const view = render(ComposerTelemetry, { props: { pane } });
    expect(view.getByLabelText('7-day limit: awaiting first update')).toBeInTheDocument();
  });

  it('switches between rings (% + icons) and mini bars with stacked dual bars for scoped limits', async () => {
    setProviderRateLimits({
      provider: 'claude',
      updatedAt: 1,
      limits: [
        { limitId: 'five_hour', limitName: '', windowMins: 300, usedPercent: 24, resetsAt: 0 },
        { limitId: 'seven_day', limitName: '', windowMins: 10080, usedPercent: 68, resetsAt: 0 },
        { limitId: 'seven_day_sonnet', limitName: 'Sonnet', windowMins: 10080, usedPercent: 84, resetsAt: 0 },
      ],
    });
    const pane = await makeLockedPane('claude');
    pane.setContextWindow({ usedTokens: 150_000, maxTokens: 1_000_000, usedPercentage: 15 });

    await applySettings({
      composerMeterStyle: 'rings',
      composerMeterLabel: 'icon-percent',
      composerMeterContextIcon: true,
    });
    const { getByTestId } = render(ComposerTelemetry, { props: { pane } });

    const ring5h = getByTestId('composer-rate-limit-5h');
    expect(ring5h.querySelector('svg text')?.textContent).toBe('24');
    expect(ring5h.querySelector('[data-meter-icon="clock"]')).not.toBeNull();
    const ring7d = getByTestId('composer-rate-limit-7d');
    expect(ring7d.querySelector('svg text')?.textContent).toBe('68');
    expect(ring7d.querySelector('[data-meter-icon="calendar"]')).not.toBeNull();
    expect(ring7d.querySelector('[data-meter-arc="inner"]')).not.toBeNull();
    expect(getByTestId('composer-context-meter').querySelector('[data-meter-icon="brain"]')).not.toBeNull();

    await applySettings({
      composerMeterStyle: 'bars',
      composerMeterLabel: 'percent',
      composerMeterContextIcon: false,
    });
    await waitFor(() => {
      expect(getByTestId('composer-telemetry')).toHaveAttribute('data-meter-style', 'bars');
    });
    expect(getByTestId('composer-rate-limit-5h').textContent).toContain('5h');
    expect(getByTestId('composer-rate-limit-5h').textContent).toContain('24%');
    expect(getByTestId('composer-rate-limit-5h').querySelector('[data-meter-bar="single"]')).not.toBeNull();
    expect(getByTestId('composer-rate-limit-7d').querySelector('[data-meter-bar="stacked"]')).not.toBeNull();
    expect(getByTestId('composer-rate-limit-7d').querySelector('[data-meter-bar-fill="inner"]')).not.toBeNull();
    expect(getByTestId('composer-context-meter').querySelector('[data-meter-icon="brain"]')).toBeNull();
    expect(getByTestId('composer-context-meter').textContent).toContain('15%');
  });

  it('respects individual visibility toggles for 5h, 7d, context, tokens, and cost', async () => {
    setProviderRateLimits({
      provider: 'claude',
      updatedAt: 1,
      limits: [
        { limitId: 'five_hour', limitName: '', windowMins: 300, usedPercent: 24, resetsAt: 0 },
        { limitId: 'seven_day', limitName: '', windowMins: 10080, usedPercent: 68, resetsAt: 0 },
      ],
    });
    const pane = await makeLockedPane('claude');
    setBindingMock('GetUsageStats', async () => makeStats().buckets);
    pane.setContextWindow({ usedTokens: 150_000, maxTokens: 1_000_000, usedPercentage: 15 });

    await applySettings({
      composerShowMeter5h: false,
      composerShowMeter7d: true,
      composerShowMeterContext: false,
      composerShowUsageTokens: false,
      composerShowUsageCost: true,
    });

    const { queryByTestId, findByTestId } = render(ComposerTelemetry, {
      props: { pane },
    });

    expect(queryByTestId('composer-rate-limit-5h')).toBeNull();
    expect(queryByTestId('composer-rate-limit-7d')).not.toBeNull();
    expect(queryByTestId('composer-context-meter')).toBeNull();

    const usageBtn = await findByTestId('usage-chip-trigger');
    expect(usageBtn.textContent?.trim()).toBe('$8.85');

    await applySettings({
      composerShowUsageTokens: false,
      composerShowUsageCost: false,
    });
    await waitFor(() => expect(queryByTestId('usage-chip-trigger')).toBeNull());
  });

  it('offers context breakdown only once the draft materializes', async () => {
    const usage = setBindingMock('GetThreadContextUsage', async () => ({
      available: false,
      reason: 'No session yet.',
    }));
    const pane = createThreadPane();
    pane.startDraftPlaceholder(
      { id: 'p-1', name: 'p', path: '/tmp', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false },
      'chat',
    );
    pane.applyDraftPlaceholderDefaults({
      provider: 'claude',
      model: 'claude-opus-4-7',
      contextWindow: 1_000_000,
    });

    const { getByLabelText, findByText, queryByText } = render(ComposerTelemetry, {
      props: { pane },
    });
    await fireEvent.mouseEnter(getByLabelText(/Context Window/));
    expect(await findByText('0% used')).toBeInTheDocument();
    expect(queryByText('Show exact breakdown')).toBeNull();

    setBindingMock('CreateThread', async () =>
      makeThread({ id: 'thread-live', provider: 'claude', contextWindow: 1_000_000, isDraft: true }),
    );
    expect(await pane.ensureMaterializedThread()).toBe('thread-live');
    await fireEvent.click(await findByText('Show exact breakdown'));
    expect(await findByText('No session yet.')).toBeInTheDocument();
    expect(usage.mock.calls).toEqual([['thread-live']]);
  });

  it.each([
    { provider: 'claude' as const, limit5h: 'five_hour', limit7d: 'seven_day' },
    { provider: 'codex' as const, limit5h: 'codex', limit7d: 'codex' },
  ])(
    'mounts/unmounts 5h meter dynamically for $provider while preserving the 7d meter DOM node',
    async ({ provider, limit5h, limit7d }) => {
      const pane = await makeLockedPane(provider);
      setProviderRateLimits({
        provider,
        updatedAt: 1,
        limits: [{ limitId: limit7d, limitName: '', windowMins: 10080, usedPercent: 40, resetsAt: 0 }],
      });
      const { getByTestId, queryByTestId } = render(ComposerTelemetry, {
        props: { pane },
      });

      const node7dBefore = getByTestId('composer-rate-limit-7d');
      expect(queryByTestId('composer-rate-limit-5h')).toBeNull();

      setProviderRateLimits({
        provider,
        updatedAt: 2,
        limits: [
          { limitId: limit5h, limitName: '', windowMins: 300, usedPercent: 18, resetsAt: 0 },
          { limitId: limit7d, limitName: '', windowMins: 10080, usedPercent: 42, resetsAt: 0 },
        ],
      });
      await waitFor(() => expect(queryByTestId('composer-rate-limit-5h')).not.toBeNull());
      expect(getByTestId('composer-rate-limit-7d')).toBe(node7dBefore);

      setProviderRateLimits({
        provider,
        updatedAt: 3,
        complete: true,
        limits: [{ limitId: limit7d, limitName: '', windowMins: 10080, usedPercent: 43, resetsAt: 0 }],
      });
      await waitFor(() => expect(queryByTestId('composer-rate-limit-5h')).toBeNull());
      expect(getByTestId('composer-rate-limit-7d')).toBe(node7dBefore);
    },
  );

  it('resolves session vs selected account metadata and compact rail meter/usage predicates', async () => {
    const pane = await makeLockedPane('claude');
    setProviderAccount(
      'claude',
      { email: 'selected@example.com', subscriptionType: 'Max' },
      'acc-selected',
    );

    // No session account yet: falls back to selected provider account.
    let target = resolveComposerMeterTarget(pane, makeSettings());
    expect(target.accountId).toBe('acc-selected');
    expect(target.accountEmail).toBe('selected@example.com');
    expect(target.accountPlan).toBe('Max');

    // Connected session account on a different account uses session metadata.
    pane.setProviderSessionAccount({
      threadId: 'thread-1',
      provider: 'claude',
      accountId: 'acc-session',
      connected: true,
      account: { email: 'session@example.com', subscriptionType: 'Pro' },
    });
    target = resolveComposerMeterTarget(pane, makeSettings());
    expect(target.accountId).toBe('acc-session');
    expect(target.accountEmail).toBe('session@example.com');
    expect(target.accountPlan).toBe('Pro');

    // Connected session account matching selected account enriches missing fields from selected.
    pane.setProviderSessionAccount({
      threadId: 'thread-1',
      provider: 'claude',
      accountId: 'acc-selected',
      connected: true,
      account: { email: '', subscriptionType: '' },
    });
    target = resolveComposerMeterTarget(pane, makeSettings());
    expect(target.accountId).toBe('acc-selected');
    expect(target.accountEmail).toBe('selected@example.com');
    expect(target.accountPlan).toBe('Max');

    // usageChipVisible honors tokens/cost toggles and errors consistently.
    const priced = makeStats(500, 1.25);
    expect(usageChipVisible(priced, { composerShowUsageTokens: false, composerShowUsageCost: false })).toBe(false);
    expect(usageChipVisible(priced, { composerShowUsageTokens: false, composerShowUsageCost: true })).toBe(true);
    const unpricedZero = makeStats(500, 0);
    unpricedZero.buckets![0].unpricedRows = 1;
    expect(usageChipVisible(unpricedZero, { composerShowUsageTokens: false, composerShowUsageCost: true })).toBe(false);
  });
});
