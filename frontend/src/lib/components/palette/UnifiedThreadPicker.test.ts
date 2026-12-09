import { makeThread as makeBaseThread } from '../../../test/helpers/chat';
import { beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import UnifiedThreadPicker from './UnifiedThreadPicker.svelte';
import { requestPickerToggleInput } from '../../stores/uiChannels';
import { createThreadPane } from '../../stores/thread.svelte';
import { loadSidebarCatalogs } from '../../stores/sidebarCatalogs';
import {
  projectTurnStarted,
} from '../../stores/threadStatuses.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { installAnimateShim } from '../../../test/integration/_helpers';
import type { Thread } from '../../types/models';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { __resetEntityIndexForTest, noteThread } from '../../transport/entityIndex';
import { UNREACHABLE_SETTLE_MS } from '../../stores/transportStatus.svelte';
import { tick } from 'svelte';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { makeSettings } from '../../../test/helpers/settings';

beforeAll(installAnimateShim);

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    projectId: undefined,
    title: 'Test Thread',
    workspacePath: '/home/me/work/alpha',
    projectPath: '/home/me/work/alpha',
    ...overrides,
  });
}

async function seedThreads(threads: Thread[]): Promise<void> {
  setBindingMock('ListThreads', async () => threads);
  await loadSidebarCatalogs();
}

beforeEach(async () => {
  setBindingMock('SwitchThread', async () => {});
  await seedThreads([]);
});

function makePane() {
  return createThreadPane();
}

function markThreadRunning(threadId: string): void {
  projectTurnStarted(threadId, `turn:${threadId}`, 0, 0);
}

// ---- Assistants turned off ----

// While assistants are off, the picker offers none of their threads: an
// assistant's current thread, a past thread or a helper. On again, they
// are offered as before.
describe('<UnifiedThreadPicker> — assistants turned off', () => {
  it('offers no thread under an assistant while assistants are off', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'plain', title: 'Plain' }),
      makeFixtureThread({ id: 'agent', title: 'Ops', agentId: 'ops' }),
      makeFixtureThread({ id: 'past', title: 'Earlier Ops', pastAgentId: 'ops' }),
      makeFixtureThread({ id: 'helper', title: 'Research', helperOfAgentId: 'ops' }),
    ]);
    applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
    const view = render(UnifiedThreadPicker, { open: true, pane: makePane(), onClose: vi.fn() });
    const hits = () => Array.from(view.container.ownerDocument.querySelectorAll<HTMLElement>('[data-testid^="thread-picker-hit-"]'), (el) => el.dataset.testid);
    expect(hits()).toEqual(['thread-picker-hit-plain']);
    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
    await tick();
    expect(hits()?.sort()).toEqual(['thread-picker-hit-agent', 'thread-picker-hit-helper', 'thread-picker-hit-past', 'thread-picker-hit-plain']);
  });

  // Each thread by its own computer's setting: this computer's assistant is
  // offered while the laptop has its off, and the other way round.
  it("offers each computer's assistants by that computer's setting", async () => {
    await seedThreads([
      makeFixtureThread({ id: 'agent', title: 'Ops', agentId: 'ops' }),
      makeFixtureThread({ id: 'remote-agent', title: 'Scout', agentId: 'scout' }),
    ]);
    stageBackend();
    noteThread('remote-agent', 'laptop', 2);
    try {
      applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
      applySettingsSnapshot(makeSettings({ assistantsEnabled: false }), 'laptop');
      const view = render(UnifiedThreadPicker, { open: true, pane: makePane(), onClose: vi.fn() });
      const hits = () => Array.from(view.container.ownerDocument.querySelectorAll<HTMLElement>('[data-testid^="thread-picker-hit-"]'), (el) => el.dataset.testid);
      expect(hits()).toEqual(['thread-picker-hit-agent']);
      applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
      applySettingsSnapshot(makeSettings({ assistantsEnabled: true }), 'laptop');
      await tick();
      expect(hits()).toEqual(['thread-picker-hit-remote-agent']);
    } finally {
      resetStagedBackends();
      __resetEntityIndexForTest();
      applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
    }
  });
});

// ---- Visibility ----

describe('<UnifiedThreadPicker> — visibility', () => {
  it('renders nothing when closed', async () => {
    await seedThreads([makeFixtureThread({ id: 'a', title: 'Alpha' })]);
    const pane = makePane();
    const { queryByTestId } = render(UnifiedThreadPicker, {
      open: false,
      pane,
      onClose: vi.fn(),
    });
    expect(queryByTestId('thread-picker')).toBeNull();
  });

  it('the picker toggle request moves focus between the input and the list, and stops once closed', async () => {
    await seedThreads([makeFixtureThread({ id: 'a', title: 'Alpha' })]);
    const pane = makePane();
    const view = render(UnifiedThreadPicker, { open: true, pane, onClose: vi.fn() });
    const input = view.getByTestId('thread-picker-input');
    input.focus();
    requestPickerToggleInput();
    expect(document.activeElement).toBe(view.getByTestId('thread-picker'));
    requestPickerToggleInput();
    expect(document.activeElement).toBe(input);
    await view.rerender({ open: false, pane, onClose: vi.fn() });
    expect(() => requestPickerToggleInput()).not.toThrow();
  });

  it('renders the dialog when open and shows every non-archived thread', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'a', title: 'Alpha' }),
      makeFixtureThread({ id: 'b', title: 'Bravo' }),
    ]);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    expect(getByTestId('thread-picker')).toBeInTheDocument();
    expect(getByTestId('thread-picker-hit-a')).toBeInTheDocument();
    expect(getByTestId('thread-picker-hit-b')).toBeInTheDocument();
  });

  it('excludes archived threads from the list', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'live', title: 'Live' }),
      makeFixtureThread({ id: 'gone', title: 'Archived One', archived: true }),
    ]);
    const pane = makePane();
    const { getByTestId, queryByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    expect(getByTestId('thread-picker-hit-live')).toBeInTheDocument();
    expect(queryByTestId('thread-picker-hit-gone')).toBeNull();
  });

  it('excludes workflow-owned thread modes', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'visible', title: 'Visible' }),
      makeFixtureThread({ id: 'phase', title: 'Phase', mode: 'workflow' }),
      makeFixtureThread({ id: 'studio', title: 'Studio', mode: 'workflow-studio' }),
      makeFixtureThread({ id: 'triage', title: 'Triage', mode: 'workflow-triage' }),
    ]);
    const { getByTestId, queryByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane: makePane(),
      onClose: vi.fn(),
    });
    expect(getByTestId('thread-picker-hit-visible')).toBeInTheDocument();
    expect(queryByTestId('thread-picker-hit-phase')).toBeNull();
    expect(queryByTestId('thread-picker-hit-studio')).toBeNull();
    expect(queryByTestId('thread-picker-hit-triage')).toBeNull();
  });

  it('shows an empty-state message when the store has no visible threads', async () => {
    await seedThreads([]);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    expect(getByTestId('thread-picker-empty').textContent).toContain('No threads yet');
  });

  it('shows the "no match" empty state when a filter excludes every thread', async () => {
    await seedThreads([makeFixtureThread({ id: 'a', title: 'Alpha' })]);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    await fireEvent.input(getByTestId('thread-picker-input'), { target: { value: 'zzz' } });
    expect(getByTestId('thread-picker-empty').textContent).toContain('zzz');
  });
});

// ---- Filtering ----

describe('<UnifiedThreadPicker> — filtering', () => {
  it.each([
    { field: 'title substring (case-insensitive)', a: { title: 'Refactor storage layer' }, b: { title: 'Design system spike' }, query: 'DESIGN' },
    { field: 'project path', a: { title: 'Alpha', projectPath: '/home/me/work/alpha' }, b: { title: 'Bravo', projectPath: '/home/me/work/bravo' }, query: 'bravo' },
  ])('filters by $field', async ({ a, b, query }) => {
    await seedThreads([makeFixtureThread({ id: 'a', ...a }), makeFixtureThread({ id: 'b', ...b })]);
    const pane = makePane();
    const { getByTestId, queryByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    await fireEvent.input(getByTestId('thread-picker-input'), { target: { value: query } });
    expect(getByTestId('thread-picker-hit-b')).toBeInTheDocument();
    expect(queryByTestId('thread-picker-hit-a')).toBeNull();
  });

  it('ranks prefix matches above plain substring matches', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'sub', title: 'My api thing' }),
      makeFixtureThread({ id: 'pre', title: 'api client' }),
    ]);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    await fireEvent.input(getByTestId('thread-picker-input'), { target: { value: 'api' } });
    const results = getByTestId('thread-picker-results');
    const ordered = Array.from(results.querySelectorAll('[data-testid^="thread-picker-hit-"]')).map(
      (el) => el.getAttribute('data-testid'),
    );
    expect(ordered[0]).toBe('thread-picker-hit-pre');
    expect(ordered[1]).toBe('thread-picker-hit-sub');
  });

  it.each([
    { rule: 'matching substrings with <mark>', title: 'Release pipeline', query: 'release', marked: 'Release' },
    { rule: 'by its own filter rule, at the match after a character whose lower case is longer', title: 'İzmir ÉCOLE notes', query: 'école', marked: 'ÉCOLE' },
  ])('highlights $rule', async ({ title, query, marked }) => {
    await seedThreads([makeFixtureThread({ id: 'a', title })]);
    const pane = makePane();
    const { getByTestId, findByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    await fireEvent.input(getByTestId('thread-picker-input'), { target: { value: query } });
    const row = await findByTestId('thread-picker-hit-a');
    expect([...row.querySelectorAll('mark')].map((mark) => mark.textContent)).toEqual([marked]);
  });

  it('shows the "N more — refine your query" footer when results exceed the cap', async () => {
    const many: Thread[] = [];
    for (let i = 0; i < 55; i += 1) {
      many.push(makeFixtureThread({ id: `t${i}`, title: `Thread ${i}` }));
    }
    await seedThreads(many);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    const overflow = getByTestId('thread-picker-overflow');
    expect(overflow.textContent).toContain('5 more');
    expect(overflow.textContent).toContain('refine your query');
  });

  it('does not render the overflow footer when results fit under the cap', async () => {
    await seedThreads([makeFixtureThread({ id: 'a', title: 'Alpha' })]);
    const pane = makePane();
    const { queryByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    expect(queryByTestId('thread-picker-overflow')).toBeNull();
  });

  it('resets the query on reopen', async () => {
    await seedThreads([makeFixtureThread({ id: 'a', title: 'Alpha' })]);
    const pane = makePane();
    const { getByTestId, rerender } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    await fireEvent.input(getByTestId('thread-picker-input'), { target: { value: 'stale' } });
    await rerender({ open: false, pane, onClose: vi.fn() });
    await rerender({ open: true, pane, onClose: vi.fn() });
    expect((getByTestId('thread-picker-input') as HTMLInputElement).value).toBe('');
  });
});

// ---- Keyboard navigation ----

describe('<UnifiedThreadPicker> — keyboard', () => {
  it('ArrowDown / ArrowUp wrap the active index', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'a', title: 'Alpha' }),
      makeFixtureThread({ id: 'b', title: 'Bravo' }),
      makeFixtureThread({ id: 'c', title: 'Charlie' }),
    ]);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    // Arrow / Enter are now caught at the dialog body level (the
    // `thread-picker` div) so the search <input> keeps receiving
    // alphanumeric keystrokes it cares about. The backdrop still owns
    // Escape via Modal.
    const body = getByTestId('thread-picker');
    expect(getByTestId('thread-picker-hit-a').getAttribute('aria-current')).toBe('true');
    await fireEvent.keyDown(body, { key: 'ArrowDown' });
    expect(getByTestId('thread-picker-hit-b').getAttribute('aria-current')).toBe('true');
    await fireEvent.keyDown(body, { key: 'ArrowDown' });
    expect(getByTestId('thread-picker-hit-c').getAttribute('aria-current')).toBe('true');
    // Wrap forward.
    await fireEvent.keyDown(body, { key: 'ArrowDown' });
    expect(getByTestId('thread-picker-hit-a').getAttribute('aria-current')).toBe('true');
    // Wrap backward.
    await fireEvent.keyDown(body, { key: 'ArrowUp' });
    expect(getByTestId('thread-picker-hit-c').getAttribute('aria-current')).toBe('true');
    // Backdrop is still the place Escape lands.
    expect(document.querySelector('[data-modal-backdrop]')).not.toBeNull();
  });

  it('clamps the active index when a query narrows the hits, and keeps it when they grow back', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'a', title: 'Alpha' }),
      makeFixtureThread({ id: 'b', title: 'Bravo' }),
      makeFixtureThread({ id: 'c', title: 'Charlie' }),
    ]);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, { open: true, pane, onClose: vi.fn() });
    const body = getByTestId('thread-picker');
    await fireEvent.keyDown(body, { key: 'ArrowUp' });
    expect(getByTestId('thread-picker-hit-c').getAttribute('aria-current')).toBe('true');

    const input = getByTestId('thread-picker-input');
    await fireEvent.input(input, { target: { value: 'br' } });
    expect(getByTestId('thread-picker-hit-b').getAttribute('aria-current')).toBe('true');

    await fireEvent.input(input, { target: { value: '' } });
    expect(getByTestId('thread-picker-hit-a').getAttribute('aria-current')).toBe('true');
  });

  it('does not open a thread while an IME composition is active', async () => {
    // Thread ids are unique to this test: `openThreadFromNavigation` reveals
    // an already-open pane instead of loading into ours, and panes opened by
    // earlier tests in this file outlive them.
    await seedThreads([
      makeFixtureThread({ id: 'ime-a', title: 'Alpha' }),
      makeFixtureThread({ id: 'ime-b', title: 'Bravo' }),
    ]);
    const onClose = vi.fn();
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, { open: true, pane, onClose });
    const body = getByTestId('thread-picker');
    await fireEvent.keyDown(body, { key: 'ArrowDown' });

    await fireEvent.keyDown(body, { key: 'Enter', isComposing: true });
    await Promise.resolve();
    expect(onClose).not.toHaveBeenCalled();
    expect(pane.threadId).toBeNull();

    // Control: the same keystroke outside a composition switches threads.
    await fireEvent.keyDown(body, { key: 'Enter' });
    await waitFor(() => expect(pane.threadId).toBe('ime-b'));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it('Escape calls onClose', async () => {
    await seedThreads([makeFixtureThread({ id: 'a', title: 'Alpha' })]);
    const onClose = vi.fn();
    const pane = makePane();
    render(UnifiedThreadPicker, { open: true, pane, onClose });
    const backdrop = document.querySelector('[data-modal-backdrop]')!;
    await fireEvent.keyDown(backdrop, { key: 'Escape' });
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});

// ---- Click interactions ----

describe('<UnifiedThreadPicker> — interactions', () => {
  it('clicking a hit switches the pane and closes the dialog', async () => {
    await seedThreads([makeFixtureThread({ id: 'a', title: 'Alpha' })]);
    const onClose = vi.fn();
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, { open: true, pane, onClose });
    await fireEvent.click(getByTestId('thread-picker-hit-a'));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(pane.threadId).toBe('a');
  });

  it('clicking the backdrop closes but clicking the dialog does not', async () => {
    await seedThreads([makeFixtureThread({ id: 'a', title: 'Alpha' })]);
    const onClose = vi.fn();
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, { open: true, pane, onClose });
    // Clicking the dialog body should not dismiss — Modal only closes
    // when the click originates on the backdrop itself.
    await fireEvent.click(getByTestId('thread-picker'));
    expect(onClose).not.toHaveBeenCalled();
    const backdrop = document.querySelector('[data-modal-backdrop]') as HTMLElement;
    await fireEvent.click(backdrop);
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});

// ---- Status dot rendering ----

describe('<UnifiedThreadPicker> — status dots', () => {
  it('renders a status dot for non-idle threads and omits it when idle', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'idle', title: 'Quiet' }),
      makeFixtureThread({ id: 'busy', title: 'Busy' }),
    ]);
    markThreadRunning('busy');
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    const busyRow = getByTestId('thread-picker-hit-busy');
    const idleRow = getByTestId('thread-picker-hit-idle');
    // The busy row carries the explicit status dot.
    expect(busyRow.querySelector('[data-testid="thread-picker-status-dot"]')).not.toBeNull();
    expect(
      busyRow.querySelector('[data-testid="thread-picker-status-dot"]')?.getAttribute('data-status'),
    ).toBe('running');
    // The idle row doesn't.
    expect(idleRow.querySelector('[data-testid="thread-picker-status-dot"]')).toBeNull();
  });

  it("shows an unreachable computer's status still and labelled as its last report, once it has been down a while", async () => {
    await seedThreads([makeFixtureThread({ id: 'remote', title: 'Remote' })]);
    vi.useFakeTimers();
    const laptop = stageBackend({ status: 'reconnecting' });
    // Newer than the claim the catalog read above made for home.
    noteThread('remote', 'laptop', 2);
    markThreadRunning('remote');
    try {
      const { getByTestId } = render(UnifiedThreadPicker, { open: true, pane: makePane(), onClose: vi.fn() });
      const dot = getByTestId('thread-picker-hit-remote').querySelector('[data-testid="thread-picker-status-dot"]');
      vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 1);
      await tick();
      expect(dot).toHaveClass('animate-pulse');
      expect(dot?.getAttribute('aria-label')).toBe('Working');
      vi.advanceTimersByTime(1);
      await tick();
      expect(dot).not.toHaveClass('animate-pulse');
      expect(dot?.getAttribute('aria-label')).toMatch(/^Last known: Working\. .+ is unreachable$/);
      laptop.setStatus('connected');
      await tick();
      expect(dot?.getAttribute('aria-label')).toBe('Working');
    } finally {
      resetStagedBackends();
      __resetEntityIndexForTest();
      vi.useRealTimers();
    }
  });

  it('renders durable Interrupted from the thread row without a live event', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'interrupted', title: 'Stopped', hasIncompleteTurn: true }),
    ]);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });

    const dot = getByTestId('thread-picker-status-dot');
    expect(dot.getAttribute('data-status')).toBe('interrupted');
    expect(dot.getAttribute('aria-label')).toBe('Interrupted');
    expect(dot.classList.contains('border-warning')).toBe(true);
    expect(dot.classList.contains('bg-transparent')).toBe(true);
  });

  it('lets live status override durable Interrupted', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'interrupted', title: 'Stopped', hasIncompleteTurn: true }),
    ]);
    markThreadRunning('interrupted');
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });

    const dot = getByTestId('thread-picker-status-dot');
    expect(dot.getAttribute('data-status')).toBe('running');
    expect(dot.getAttribute('aria-label')).toBe('Working');
  });
});

// ---- Project basename + worktree badge ----

describe('<UnifiedThreadPicker> — row metadata', () => {
  it('renders the project basename on the right of each row', async () => {
    await seedThreads([
      makeFixtureThread({ id: 'a', title: 'Alpha', projectPath: '/home/me/work/alpha' }),
    ]);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    expect(getByTestId('thread-picker-hit-a').textContent).toContain('alpha');
  });

  it('renders a worktree badge when the thread was created in a worktree', async () => {
    await seedThreads([
      makeFixtureThread({
        id: 'wt',
        title: 'Worktree thread',
        projectPath: '/home/me/work/alpha',
        worktreePath: '/home/me/work/alpha/.worktrees/foo',
      }),
    ]);
    const pane = makePane();
    const { getByTestId } = render(UnifiedThreadPicker, {
      open: true,
      pane,
      onClose: vi.fn(),
    });
    expect(getByTestId('thread-picker-hit-wt').textContent).toContain('worktree');
  });
});
