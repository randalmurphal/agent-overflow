import { makeThread as makeBaseThread } from '../../../../test/helpers/chat';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';

import ComposerToolbar from './ComposerToolbar.svelte';
import { createThreadPane, type ThreadPane } from '../../../stores/thread.svelte';
import {
  setProviderAccount,
} from '../../../stores/accountInfo.svelte';
import {
  setProviderRateLimits,
} from '../../../stores/rateLimitsInfo.svelte';
import { makeItem } from '../../../../test/helpers/chat';
import { setBindingMock } from '../../../../test/mocks/bindings-app';
import { modelCatalog } from '../../../../test/helpers/modelCatalog';
import { ThreadMCPServer } from '../../../stores/bindings';
import { refreshMcpServers } from '../../../stores/mcpServers.svelte';
import { openComposerPicker } from '../../../stores/composerPickerRegistry.svelte';
import type { PopoverFloatingEl } from '../../../utils/popoverOwnership';
import type { Thread } from '../../../types/models';
import type { SendButtonAction } from './sendButtonTypes';

interface ToolbarTestProps {
  pane: ThreadPane;
  canSend: boolean;
  isTurnActive: boolean;
  sendLabel: string;
  sendAction: SendButtonAction;
  hasCurrentPlan: boolean;
  onSend: () => void;
  onInterrupt: () => void;
}

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    projectId: undefined,
    title: 'Test',
    workspacePath: '/tmp',
    projectPath: '/tmp',
    mode: 'plan',
    model: 'claude-opus-4-7',
    reasoningEffort: 'xhigh',
    contextWindow: 1000000,
    runtimeMode: 'full-access',
    ...overrides,
  });
}

function toolbarProps(
  pane = (() => {
    const p = createThreadPane();
    p.replaceThread(makeFixtureThread());
    return p;
  })(),
  overrides: Partial<ToolbarTestProps> = {},
): ToolbarTestProps {
  return {
    pane,
    canSend: true,
    isTurnActive: false,
    sendLabel: 'Implement',
    sendAction: 'implement' as const,
    hasCurrentPlan: true,
    onSend: () => {},
    onInterrupt: () => {},
    ...overrides,
  };
}

function renderToolbar(thread: Thread = makeFixtureThread()) {
  const pane = createThreadPane();
  pane.replaceThread(thread);
  return render(ComposerToolbar, { props: toolbarProps(pane) });
}

function installToolbarDimensions(
  requiredFullWidth: number | (() => number),
  availableWidth = 520,
  // jsdom applies no CSS, so the width a denser rung would free is
  // scripted here: hiding the collapsible labels saves this many pixels,
  // mirroring the real coupling where data-density changes scrollWidth.
  compactSavings = 140,
  // Rolling the pickers up saves this much more; the tight rung below it
  // is not scripted, so a case that expects `minimal` must fit here.
  minimalSavings = 200,
) {
  const clientSpy = vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get')
    .mockImplementation(function clientWidth(this: HTMLElement) {
      return this.dataset.testid === 'composer-toolbar' ? availableWidth : 0;
    });
  const scrollSpy = vi.spyOn(HTMLElement.prototype, 'scrollWidth', 'get')
    .mockImplementation(function scrollWidth(this: HTMLElement) {
      const width = typeof requiredFullWidth === 'function'
        ? requiredFullWidth()
        : requiredFullWidth;
      if (this.dataset.testid !== 'composer-toolbar') return 0;
      if (this.dataset.density === 'full' || this.dataset.density === undefined) return width;
      if (this.dataset.density === 'compact') return width - compactSavings;
      return width - compactSavings - minimalSavings;
    });

  return () => {
    clientSpy.mockRestore();
    scrollSpy.mockRestore();
  };
}

describe('<ComposerToolbar>', () => {
  let restoreAnimationFrame: (() => void) | undefined;
  let restoreDimensions: (() => void) | undefined;

  beforeEach(() => {
    // The composer loads its provider's model list.
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    const frame = vi.spyOn(window, 'requestAnimationFrame')
      .mockImplementation((callback: FrameRequestCallback) => {
        callback(0);
        return 0;
      });
    const cancel = vi.spyOn(window, 'cancelAnimationFrame').mockImplementation(() => {});
    restoreAnimationFrame = () => {
      frame.mockRestore();
      cancel.mockRestore();
    };
  });

  afterEach(() => {
    restoreDimensions?.();
    restoreDimensions = undefined;
    restoreAnimationFrame?.();
    restoreAnimationFrame = undefined;
  });

  it.each([
    { name: 'compacts collapsible toolbar labels when full contents overflow', width: 640, density: 'compact' },
    { name: 'keeps full toolbar labels when full contents fit', width: 500, density: 'full' },
  ])('$name', async ({ width, density }) => {
    restoreDimensions = installToolbarDimensions(width);
    const { getByTestId, getAllByText } = renderToolbar();

    await waitFor(() => {
      expect(getByTestId('composer-toolbar')).toHaveAttribute('data-density', density);
    });
    expect(getAllByText('Plan').some((el) =>
      el.getAttribute('data-composer-toolbar-label') === 'collapsible',
    )).toBe(true);
  });

  function installAsyncAnimationFrame() {
    restoreAnimationFrame?.();
    const timers = new Map<number, ReturnType<typeof setTimeout>>();
    let nextId = 1;
    const frame = vi.spyOn(window, 'requestAnimationFrame')
      .mockImplementation((callback: FrameRequestCallback) => {
        const id = nextId++;
        const timer = setTimeout(() => {
          timers.delete(id);
          callback(performance.now());
        }, 0);
        timers.set(id, timer);
        return id;
      });
    const cancel = vi.spyOn(window, 'cancelAnimationFrame')
      .mockImplementation((id: number) => {
        const timer = timers.get(id);
        if (timer !== undefined) {
          clearTimeout(timer);
          timers.delete(id);
        }
      });
    restoreAnimationFrame = () => {
      for (const timer of timers.values()) {
        clearTimeout(timer);
      }
      timers.clear();
      frame.mockRestore();
      cancel.mockRestore();
    };
  }

  it('the minimal rung keeps the model and the meters and rolls the other pickers up', async () => {
    // The model and the meters are what a phone user reads before sending;
    // the other pickers are one tap further away, not gone. Everything is
    // mounted at every rung (the rung is CSS), so the assertion is that
    // the roll-up exists, that it carries no model row (the model stays a
    // control), and that its row opens the picker the chord would —
    // through the same registry handle.
    restoreDimensions = installToolbarDimensions(800);
    // The suite's synchronous rAF stub is for the density measurement; an
    // open Popover re-requests a frame per frame to follow its anchor,
    // which a synchronous stub turns into unbounded recursion.
    installAsyncAnimationFrame();
    const { container, getByTestId, getByRole, queryByRole } = renderToolbar();
    await waitFor(() => {
      expect(getByTestId('composer-toolbar')).toHaveAttribute('data-density', 'minimal');
    });
    expect(container.querySelectorAll('[data-composer-toolbar-meter]').length).toBeGreaterThan(0);
    // The model trigger is outside the picker box the rung hides.
    const modelTrigger = getByTestId('composer-model-menu-trigger');
    expect(modelTrigger.closest('[data-composer-toolbar-pickers]')).toBeNull();
    const effortTrigger = getByTestId('composer-effort-trigger');
    expect(effortTrigger.closest('[data-composer-toolbar-pickers]')).not.toBeNull();
    expect(effortTrigger).toHaveAttribute('aria-expanded', 'false');
    await fireEvent.click(getByTestId('composer-pickers-rollup'));
    expect(queryByRole('menuitem', { name: 'Model…' })).toBeNull();
    await fireEvent.click(getByRole('menuitem', { name: /^Effort…/ }));
    await waitFor(() => {
      expect(effortTrigger).toHaveAttribute('aria-expanded', 'true');
    });
  });

  it('hangs a chord-opened picker from the roll-up while the rung hides its trigger', async () => {
    restoreDimensions = installToolbarDimensions(800);
    installAsyncAnimationFrame();
    const pane = createThreadPane();
    pane.replaceThread(makeFixtureThread());
    const { getByTestId } = render(ComposerToolbar, { props: toolbarProps(pane) });
    await waitFor(() => {
      expect(getByTestId('composer-toolbar')).toHaveAttribute('data-density', 'minimal');
    });
    // happy-dom applies no CSS, so the hidden trigger is stubbed as unrendered.
    vi.spyOn(getByTestId('composer-effort-trigger'), 'getClientRects').mockReturnValue([] as unknown as DOMRectList);
    expect(openComposerPicker(pane.paneId, 'effort')).toBe(true);
    const rollup = getByTestId('composer-pickers-rollup');
    await waitFor(() => {
      const anchors = [...document.querySelectorAll<PopoverFloatingEl>('[data-popover]')].map((el) => el.__popoverAnchor);
      expect(anchors).toContain(rollup);
    });
  });

  it('shows live picker selections in the rollup, including cleared settings', async () => {
    installAsyncAnimationFrame();
    let disabled = false;
    setBindingMock('ListThreadMcpServers', async () => [new ThreadMCPServer({
      provider: 'claude', name: 'configured', status: 'unknown', source: 'config', disabled,
    })]);
    const pane = createThreadPane();
    pane.replaceThread(makeFixtureThread({ fastMode: true }));
    const { getByTestId, getByRole } = render(ComposerToolbar, { props: toolbarProps(pane) });
    await fireEvent.click(getByTestId('composer-pickers-rollup'));
    await waitFor(() => {
      expect(getByRole('menuitem', { name: /^Effort…/ })).toHaveTextContent('xHigh · Fast');
      expect(getByRole('menuitem', { name: /^Access…/ })).toHaveTextContent('Full access');
      expect(getByRole('menuitem', { name: /^MCP servers…/ })).toHaveTextContent('1 enabled');
      expect(getByRole('menuitem', { name: /^Agent mode/ })).toHaveTextContent('Plan');
    });

    pane.replaceThread(makeFixtureThread({ reasoningEffort: 'low', runtimeMode: 'auto-accept-edits', mode: 'chat', fastMode: false }));
    disabled = true;
    refreshMcpServers(' claude:/tmp');
    await waitFor(() => {
      expect(getByRole('menuitem', { name: /^Effort…/ })).toHaveTextContent('Low');
      expect(getByRole('menuitem', { name: /^Effort…/ })).not.toHaveTextContent('Fast');
      expect(getByRole('menuitem', { name: /^Access…/ })).toHaveTextContent('Auto-accept edits');
      expect(getByRole('menuitem', { name: /^MCP servers…/ })).toHaveTextContent('0 enabled');
      expect(getByRole('menuitem', { name: /^Agent mode/ })).toHaveTextContent('Build');
    });
    expect(getByRole('menuitem', { name: /^Plan sidebar/ })).toHaveTextContent('Hidden');
  });

  it('renders the runtime-access, MCP, and plan toggles for a claude thread', () => {
    const { queryByTestId } = renderToolbar(makeFixtureThread({ provider: 'claude' }));
    expect(queryByTestId('composer-access-toggle')).not.toBeNull();
    expect(queryByTestId('composer-mcp-trigger')).not.toBeNull();
    expect(queryByTestId('composer-agent-mode-toggle')).not.toBeNull();
  });

  it('omits the unsupported toggles for a claude-tui thread', () => {
    // claude-tui has no AO-mediated runtime-mode / MCP / plan affordances —
    // they live inside the real TUI, reached via take-control. The composer
    // toolbar must not render those controls at all.
    const { queryByTestId } = renderToolbar(makeFixtureThread({ provider: 'claude-tui' }));
    expect(queryByTestId('composer-access-toggle')).toBeNull();
    expect(queryByTestId('composer-mcp-trigger')).toBeNull();
    expect(queryByTestId('composer-agent-mode-toggle')).toBeNull();
    // The model + effort pickers stay — claude-tui reuses claude's catalog.
    expect(queryByTestId('composer-effort-trigger')).not.toBeNull();
  });

  it('keeps the account serving the live session out of the toolbar label', () => {
    setProviderAccount(
      'codex',
      { email: 'new@example.com', subscriptionType: 'pro' },
      'new-account',
    );
    const pane = createThreadPane();
    pane.replaceThread(makeFixtureThread({ provider: 'codex', model: 'gpt-5.3-codex' }));
    pane.upsertItems([{
      rev: 0,
      id: 'user-1',
      threadId: 'thread-1',
      turnIndex: 1,
      itemIndex: 0,
      kind: 'user_text',
      role: 'user',
      status: 'completed',
      summary: 'Hello',
      createdAt: 1,
      updatedAt: 1,
    }]);
    pane.setProviderSessionAccount({
      threadId: 'thread-1',
      provider: 'codex',
      accountId: 'old-account',
      account: { email: 'old@example.com', subscriptionType: 'plus' },
      connected: true,
    });

    const { queryByTestId, queryByText } = render(ComposerToolbar, {
      props: toolbarProps(pane),
    });
    expect(queryByTestId('composer-provider-account')).toBeNull();
    expect(queryByText('old@example.com')).toBeNull();
    expect(queryByText('new@example.com')).toBeNull();
  });

  it('does not expose selected-account metadata beside the usage rings', () => {
    setProviderAccount(
      'codex',
      { email: 'fresh@example.com', subscriptionType: 'pro' },
      'same-account',
    );
    const pane = createThreadPane();
    pane.replaceThread(makeFixtureThread({ provider: 'codex', model: 'gpt-5.3-codex' }));
    pane.upsertItems([{
      rev: 0,
      id: 'user-1',
      threadId: 'thread-1',
      turnIndex: 1,
      itemIndex: 0,
      kind: 'user_text',
      role: 'user',
      status: 'completed',
      summary: 'Hello',
      createdAt: 1,
      updatedAt: 1,
    }]);
    pane.setProviderSessionAccount({
      threadId: 'thread-1',
      provider: 'codex',
      accountId: 'same-account',
      account: { email: 'stale@example.com', subscriptionType: 'plus' },
      connected: true,
    });

    const { queryByTestId, queryByText } = render(ComposerToolbar, {
      props: toolbarProps(pane),
    });
    expect(queryByTestId('composer-provider-account')).toBeNull();
    expect(queryByText('fresh@example.com')).toBeNull();
  });

  it('remeasures on a child width delivery without a container resize', async () => {
    // happy-dom's stub ResizeObserver never delivers; capture the
    // callbacks and deliver by hand. The width trigger is the RO on the
    // toolbar's direct children — a control whose rendered width moves
    // (the send label flipping, the context meter growing a digit)
    // delivers post-layout, and a text beat that moves no width delivers
    // nothing (the old subtree MutationObserver re-measured per beat).
    restoreAnimationFrame?.();
    restoreAnimationFrame = undefined;
    const queuedFrames: FrameRequestCallback[] = [];
    let nextFrame = 1;
    const frame = vi.spyOn(window, 'requestAnimationFrame')
      .mockImplementation((callback: FrameRequestCallback) => {
        queuedFrames.push(callback);
        return nextFrame++;
      });
    const cancel = vi.spyOn(window, 'cancelAnimationFrame').mockImplementation(() => {});
    restoreAnimationFrame = () => {
      frame.mockRestore();
      cancel.mockRestore();
    };

    const runNextFrame = () => {
      const callback = queuedFrames.shift();
      if (!callback) throw new Error('expected a queued toolbar measurement frame');
      callback(performance.now());
    };

    const realRO = globalThis.ResizeObserver;
    const callbacks: ResizeObserverCallback[] = [];
    class Capturing {
      constructor(callback: ResizeObserverCallback) {
        callbacks.push(callback);
      }
      observe(): void {}
      unobserve(): void {}
      disconnect(): void {}
    }
    globalThis.ResizeObserver = Capturing as unknown as typeof ResizeObserver;
    try {
      let requiredWidth = 500;
      restoreDimensions = installToolbarDimensions(() => requiredWidth);
      const pane = createThreadPane();
      pane.replaceThread(makeFixtureThread());
      const result = render(ComposerToolbar, {
        props: toolbarProps(pane, { sendLabel: 'Go' }),
      });

      runNextFrame();
      await waitFor(() => {
        expect(result.getByTestId('composer-toolbar')).toHaveAttribute('data-density', 'full');
      });

      requiredWidth = 640;
      await result.rerender(toolbarProps(pane, { sendLabel: 'Implement' }));
      for (const callback of callbacks) callback([], {} as ResizeObserver);

      expect(result.getByTestId('composer-toolbar')).toHaveAttribute('data-density', 'full');
      runNextFrame();
      await waitFor(() => {
        expect(result.getByTestId('composer-toolbar')).toHaveAttribute('data-density', 'compact');
      });
    } finally {
      globalThis.ResizeObserver = realRO;
    }
  });
});

describe('<ComposerToolbar> usage rings', () => {
  beforeEach(() => {
    // The composer loads its provider's model list.
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
  });

  const resetsAt = Math.floor(Date.now() / 1000) + 86400;
  const weekly = { limitId: 'weekly_all', limitName: 'All models', usedPercent: 40, windowMins: 10080, resetsAt };
  const session = { limitId: 'session', limitName: 'Current session', usedPercent: 12, windowMins: 300, resetsAt };

  function renderLockedToolbar(provider: 'claude' | 'codex' = 'claude') {
    setProviderAccount(provider, { email: 'a@example.test' }, 'acct');
    const pane = createThreadPane();
    pane.replaceThread(makeFixtureThread({ provider }));
    pane.upsertItem(makeItem({ id: 'user:0', kind: 'user_text', role: 'user' }));
    return render(ComposerToolbar, { props: toolbarProps(pane) });
  }

  function mountedRings(): (string | null)[] {
    return [...document.querySelectorAll('[data-testid^="composer-rate-limit-"]')]
      .map((el) => el.getAttribute('data-testid'));
  }

  it.each([
    {
      name: 'omits the 5h ring for an account whose reading has no 5h limit',
      reading: { provider: 'claude', accountId: 'acct', complete: true, limits: [weekly], updatedAt: 1 },
      rings: ['composer-rate-limit-7d'],
    },
    {
      name: 'shows only the 5h ring for an account that reports only a 5h limit',
      reading: { provider: 'claude', accountId: 'acct', complete: true, limits: [session], updatedAt: 1 },
      rings: ['composer-rate-limit-5h'],
    },
    // A scoped 5h limit alone has no account-wide ring to draw, so it must
    // not mount an empty 5h meter.
    {
      name: 'mounts no 5h ring for a scoped-only 5h limit',
      reading: { provider: 'claude', accountId: 'acct', limits: [{ ...session, limitId: 'session_scoped:fable', limitName: 'Fable' }, weekly], updatedAt: 1 },
      rings: ['composer-rate-limit-7d'],
    },
    {
      name: 'reads the 5h limit of the account serving the thread, not another saved account',
      reading: { provider: 'claude', accountId: 'other', limits: [session, weekly], updatedAt: 1 },
      rings: ['composer-rate-limit-7d'],
    },
  ])('$name', ({ reading, rings }) => {
    setProviderRateLimits(reading);
    renderLockedToolbar();
    expect(mountedRings()).toEqual(rings);
  });

  it('shows no usage rings before the thread is locked', () => {
    setProviderRateLimits({ provider: 'claude', accountId: 'acct', limits: [session, weekly], updatedAt: 1 });
    setProviderAccount('claude', { email: 'a@example.test' }, 'acct');
    const { queryByTestId } = renderToolbar();
    expect(queryByTestId('composer-rate-limit-7d')).toBeNull();
    expect(queryByTestId('composer-rate-limit-5h')).toBeNull();
  });

  it('mounts the 5h ring when a 5h limit arrives and removes it when a complete reading drops it', async () => {
    const { queryByTestId } = renderLockedToolbar();
    // Before the account has any reading, only the 7d ring shows.
    expect(mountedRings()).toEqual(['composer-rate-limit-7d']);

    setProviderRateLimits({ provider: 'claude', accountId: 'acct', complete: true, limits: [session, weekly], updatedAt: 1 });
    await waitFor(() => expect(queryByTestId('composer-rate-limit-5h')).not.toBeNull());
    // 5h sits before 7d.
    expect(mountedRings()).toEqual(['composer-rate-limit-5h', 'composer-rate-limit-7d']);

    setProviderRateLimits({ provider: 'claude', accountId: 'acct', complete: true, limits: [weekly], updatedAt: 2 });
    await waitFor(() => expect(queryByTestId('composer-rate-limit-5h')).toBeNull());
    expect(queryByTestId('composer-rate-limit-7d')).not.toBeNull();
  });

  it('applies the same rule to Codex', async () => {
    const codexWeekly = { ...weekly, limitId: 'codex', limitName: '' };
    const codexSession = { ...session, limitId: 'codex', limitName: '' };
    setProviderRateLimits({ provider: 'codex', accountId: 'acct', limits: [codexWeekly], updatedAt: 1 });
    const { queryByTestId } = renderLockedToolbar('codex');
    expect(queryByTestId('composer-rate-limit-7d')).not.toBeNull();
    expect(queryByTestId('composer-rate-limit-5h')).toBeNull();

    setProviderRateLimits({ provider: 'codex', accountId: 'acct', limits: [codexSession], updatedAt: 2 });
    await waitFor(() => expect(queryByTestId('composer-rate-limit-5h')).not.toBeNull());
  });

  it('keeps the mounted 7d meter when the 5h meter appears beside it', async () => {
    setProviderRateLimits({ provider: 'claude', accountId: 'acct', complete: true, limits: [weekly], updatedAt: 1 });
    const { getByTestId, queryByTestId } = renderLockedToolbar();
    const weeklyButton = getByTestId('composer-rate-limit-7d').querySelector('button');
    setProviderRateLimits({ provider: 'claude', accountId: 'acct', complete: true, limits: [session, weekly], updatedAt: 2 });
    await waitFor(() => expect(queryByTestId('composer-rate-limit-5h')).not.toBeNull());
    expect(getByTestId('composer-rate-limit-7d').querySelector('button')).toBe(weeklyButton);
  });
});

// Outside the suite above, whose synchronous animation frames spin the
// popover's anchor tracking.
describe('<ComposerToolbar> context meter', () => {
  beforeEach(() => {
    // The composer loads its provider's model list.
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
  });

  // The exact breakdown reads the thread's live session. A draft placeholder
  // has none, so only the materialized row offers it.
  it('offers the context breakdown only once the draft materializes', async () => {
    const usage = setBindingMock('GetThreadContextUsage', () => Promise.resolve({ available: false, reason: 'No session yet.' }));
    const pane = createThreadPane();
    pane.startDraftPlaceholder({ id: 'p-1', name: 'p', path: '/tmp', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false }, 'chat');
    pane.applyDraftPlaceholderDefaults({ provider: 'claude', model: 'claude-opus-4-7', contextWindow: 1000000 });
    const result = render(ComposerToolbar, { props: toolbarProps(pane) });

    await fireEvent.mouseEnter(result.getByLabelText(/Context Window/));
    expect(await result.findByText('0% used')).toBeTruthy();
    expect(result.queryByText('Show exact breakdown')).toBeNull();

    setBindingMock('CreateThread', async () => makeFixtureThread({ provider: 'claude', isDraft: true }));
    expect(await pane.ensureMaterializedThread()).toBe('thread-1');
    await fireEvent.click(await result.findByText('Show exact breakdown'));
    expect(await result.findByText('No session yet.')).toBeTruthy();
    expect(usage.mock.calls).toEqual([['thread-1']]);
  });
});
