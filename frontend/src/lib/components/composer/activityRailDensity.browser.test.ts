import { afterEach, expect, it } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import '../../../app.css';
import { tick } from 'svelte';
import ActivityRailHost from '../../../test/mocks/ActivityRailTestHost.svelte';
import { buildPane, makeItem, makeThread } from '../../../test/helpers/chat';
import { setProviderRateLimits } from '../../stores/rateLimitsInfo.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { UsageBucket } from '../../stores/bindings';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { updateFrontendPreferences } from '../../stores/frontendPreferences.svelte';
import { BUILTIN_SPRITES } from '../../workingIndicator/catalog';
import { raf } from '../../../test/helpers/browserFrames';
import { hydrateWorkflowAttention } from '../../stores/workflowRuns.svelte';
import type { WorkItem } from '../../types/workflow';

afterEach(() => {
  setCompactLayoutForTest(false);
});

it('protects both controls and holds the row height across sprites, widths and layout changes', async () => {
  setCompactLayoutForTest(true);
  setProviderRateLimits({
    provider: 'claude',
    updatedAt: 1,
    limits: [
      { limitId: 'session', limitName: '', windowMins: 300, usedPercent: 42, resetsAt: 0 },
      { limitId: 'weekly_all', limitName: '', windowMins: 10080, usedPercent: 68, resetsAt: 0 },
    ],
  });
  const pane = await buildPane(
    makeThread({ provider: 'claude' }),
    [makeItem({ kind: 'user_text', role: 'user', turnIndex: 1 })],
  );
  pane.setContextWindow({ usedTokens: 150_000, maxTokens: 1_000_000, usedPercentage: 15 });
  setBindingMock('ListLiveBackgroundTasks', async () => Array.from({ length: 4 }, (_, i) => makeItem({
    id: `background-${i}`, threadId: pane.threadId!, kind: 'tool_call', toolName: 'Bash',
    status: 'running', isBackground: true, summary: 'sleep 30',
  })));
  setBindingMock('ListThreadAgentRows', async () => ({ hidden: false, rows: Array.from({ length: 3 }, (_, i) => ({
    token: `agent-${i}`, callerThreadId: pane.threadId!, kind: 'spawn', threadId: `agent-thread-${i}`,
    title: `Agent ${i}`, provider: 'claude', state: 'running', createdAt: Date.now(), depth: 0,
  })) }));
  setBindingMock('ListThreadPastAgentRows', async () => ({ rows: [], total: 0 }));
  setBindingMock('GetUsageStats', async () => [new UsageBucket({
    bucket: '', outputTokens: 30800, costUsd: 5.49, turnCount: 1, unpricedRows: 0,
  })]);
  // Bound workflow runs share the Background toggle, one parked on a gate
  // so the count carries the attention tint.
  setBindingMock('WorkflowListUnresolvedItems', async () => [
    { id: 'wf-running', projectId: 'p', workflowId: 'migrate', state: 'running', createdAt: 1, originThreadId: pane.threadId! },
    { id: 'wf-parked', projectId: 'p', workflowId: 'migrate', state: 'needs-human', reason: 'gate', createdAt: 1, originThreadId: pane.threadId! },
  ] as WorkItem[]);
  await hydrateWorkflowAttention();
  pane.setLiveTodo(Array.from({ length: 6 }, (_, i) => ({ step: `Research source ${i}`, status: i < 2 ? 'completed' : 'inProgress' })));
  pane.setActiveTurn({ turnId: 'rail-layout-turn', turnIndex: 0, startedAt: Date.now() - 453000 });
  const target = document.createElement('div');
  target.style.width = '800px';
  document.body.append(target);
  const view = render(ActivityRailHost, { target, props: { pane } });
  try {
    await view.findByTestId('activity-rail-background-toggle');
    await view.findByTestId('activity-rail-agents-toggle');
    let usage = await view.findByTestId('usage-chip-trigger');
    const row = view.getByTestId('activity-rail').querySelector<HTMLElement>('[data-activity-rail-row]')!;
    const todos = view.getByTestId('activity-rail-todos-toggle');
    const background = view.getByTestId('activity-rail-background-toggle');
    const agents = view.getByTestId('activity-rail-agents-toggle');
    expect(todos.querySelector('.lucide-list-todo')).not.toBeNull();
    expect(background.querySelector('.lucide-send-to-back')).not.toBeNull();
    expect(agents.querySelector('.lucide-users-round')).not.toBeNull();
    expect(view.getByTestId('activity-rail-background-count').textContent?.trim()).toBe('6');
    expect(background).toHaveAttribute('data-attention', 'true');
    for (const compact of [false, true, false]) {
      setCompactLayoutForTest(compact);
      updateFrontendPreferences({ spinnerAnimationsEnabled: false });
      target.style.width = '800px';
      await raf();
      await raf();
      if (compact) usage = await view.findByTestId('usage-chip-trigger');
      const height = row.getBoundingClientRect().height;
      for (const width of [800, 412, 360, 288, 272, 800]) {
        target.style.width = `${width}px`;
        for (const sprite of BUILTIN_SPRITES) {
          updateFrontendPreferences({ spinnerAnimationsEnabled: true,
            spinnerDisabledAnimations: BUILTIN_SPRITES.filter(s => s.id !== sprite.id).map(s => s.id) });
          await tick();
          await raf();
          await waitFor(() => {
            expect(row.querySelector('.working-sprite')).toHaveAttribute('data-sprite-id', sprite.id);
            expect(row.scrollWidth, `${compact}/${width}/${sprite.id}`).toBeLessThanOrEqual(row.clientWidth + 1);
            for (const control of [todos, background, agents]) {
              expect(control.scrollWidth, `${width}/${sprite.id} control`).toBeLessThanOrEqual(control.clientWidth + 1);
            }
            expect(row.getBoundingClientRect().height).toBeCloseTo(height, 1);
          });
          if (compact) {
            const art = row.querySelector<HTMLElement>('.working-sprite')!;
            expect(art.getBoundingClientRect().width).toBeLessThanOrEqual(32);
            expect(usage.textContent?.trim()).toBe('30.8k');
            const ctxMeter = view.getByTestId('composer-context-meter');
            const rects = [view.getByTestId('activity-rail-working'), todos, background, agents, ctxMeter, usage].map(el => el.getBoundingClientRect());
            for (let i = 1; i < rects.length; i++) expect(rects[i].left).toBeGreaterThanOrEqual(rects[i - 1].right - 0.5);
          }
        }
      }
      updateFrontendPreferences({ spinnerAnimationsEnabled: false });
      await raf();
      expect(view.queryByTestId('activity-rail-sprite')).toBeNull();
      expect(row.getBoundingClientRect().height).toBeCloseTo(height, 1);
    }
    await fireEvent.click(todos);
    expect(todos).toHaveAttribute('aria-expanded', 'true');
    await fireEvent.click(background);
    expect(background).toHaveAttribute('aria-expanded', 'true');
    expect(view.getAllByTestId('workflow-run-tray-row').map((row) => row.dataset.itemId)).toEqual(['wf-parked', 'wf-running']);
    await fireEvent.click(agents);
    expect(agents).toHaveAttribute('aria-expanded', 'true');
    setCompactLayoutForTest(true);
    usage = await view.findByTestId('usage-chip-trigger');
    expect(view.getByTestId('composer-context-meter')).toBeInTheDocument();
    expect(view.queryByTestId('composer-rate-limit-5h')).toBeNull();
    expect(view.queryByTestId('composer-rate-limit-7d')).toBeNull();
    await fireEvent.click(usage);
    expect(await screen.findByTestId('usage-chip-limit-5h')).toMatchTextContent('42%');
    expect(await screen.findByTestId('usage-chip-limit-7d')).toMatchTextContent('68%');
    expect(await screen.findByTestId('usage-chip-context')).toMatchTextContent('15%');
    expect(await screen.findByTestId('usage-chip-cost')).toMatchTextContent('$5.49');
    // A tray row keeps its state word and truncates its title at the phone floor.
    target.style.width = '272px';
    await raf();
    for (const trayRow of view.getAllByTestId('workflow-run-tray-row')) {
      expect(trayRow.scrollWidth).toBeLessThanOrEqual(trayRow.clientWidth + 1);
      const state = trayRow.querySelector<HTMLElement>('[data-testid="workflow-run-tray-row-state"]')!;
      expect(state.scrollWidth).toBeLessThanOrEqual(state.clientWidth + 1);
      expect(trayRow.getBoundingClientRect().height).toBeGreaterThanOrEqual(36);
    }
  } finally {
    view.unmount();
    target.remove();
  }
});
