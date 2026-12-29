import { readSidebarCatalogs } from '../../../test/helpers/sidebarCatalogs';
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { page } from 'vitest/browser';
import { render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import '../../../app.css';
import ProjectThreadList from '../../../test/helpers/ProjectThreadListOfEntry.svelte';
import { renderProjectsSection } from '../../../test/helpers/projectsSection';
import { setThreadFilterQuery } from '../../stores/threadFilter.svelte';
import AssistantsSection from './AssistantsSection.svelte';
import { createThreadPane } from '../../../test/helpers/paneFactory';
import { registerPaneForTest } from '../../stores/panes.svelte';
import { syncThreadActivity } from '../../stores/eventsThreadRows';
import { getSettings } from '../../stores/settings.svelte';
import { getCollapsedGroups } from '../../stores/sidebar.svelte';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { replaceAllThreads, touchThreadActivity } from '../../stores/threads.svelte';
import { refreshThreadWorkerSummaries } from '../../stores/threadWorkerSummaries.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { projectTurnStarted } from '../../stores/threadStatuses.svelte';
import { appStorageGet } from '../../stores/appStorage';
import type { Thread, ThreadGroup } from '../../types/models';

const group: ThreadGroup = { id: 'group', projectId: 'project', name: 'Work', createdAt: 0, updatedAt: 0 };
function thread(id: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id, title: id, provider: 'claude', mode: 'chat', model: 'test', projectId: 'project',
    projectPath: '/tmp/ws', workspacePath: '/tmp/ws', createdAt: 0, updatedAt: 0,
    archived: false, ...overrides,
  };
}

afterEach(() => setCompactLayoutForTest(false));

function row(container: HTMLElement, id: string): HTMLElement {
  const element = container.querySelector<HTMLElement>(`[data-sidebar-thread-id="${id}"]`);
  if (!element) throw new Error(`Missing sidebar thread ${id}`);
  return element;
}

// Settled once a full frame passes with no finite animation running. An
// animation's finish handler runs in the frame after it finishes, and
// Svelte's transitions act there: the zero-length lead animation's handler
// starts the real one, and an exit transition's removes its element. So a
// check between a finish and its frame sees nothing running while the DOM
// is still about to change.
async function settled(container: HTMLElement): Promise<void> {
  await tick();
  for (;;) {
    await new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await tick();
    const running = container.getAnimations({ subtree: true }).filter(a =>
      a.playState === 'running' && a.effect?.getComputedTiming().endTime !== Infinity,
    );
    if (running.length === 0) return;
    await Promise.all(running.map(a => a.finished.catch(() => undefined)));
  }
}

async function sampleFocusedRow(container: HTMLElement, id: string, duration: number): Promise<void> {
  const initial = row(container, id);
  const end = performance.now() + duration;
  do {
    await new Promise<void>(resolve => requestAnimationFrame(() => resolve()));
    const active = row(container, id);
    expect(active).toBe(initial);
    expect(active.getBoundingClientRect().height).toBeGreaterThan(0);
    for (let ancestor: HTMLElement | null = active; ancestor && ancestor !== container; ancestor = ancestor.parentElement) {
      expect(Number(getComputedStyle(ancestor).opacity)).toBe(1);
    }
  } while (performance.now() < end);
}

it.each([false, true])('keeps the focused member painted while collapsing and changing focus (compact=%s)', async compact => {
  await page.viewport(compact ? 390 : 800, 700);
  setCompactLayoutForTest(compact);
  const threads = [
    thread('alpha', { groupId: group.id, updatedAt: 3 }),
    thread('beta', { groupId: group.id, updatedAt: 2 }),
    thread('loose'),
  ];
  const pane = createThreadPane();
  const other = createThreadPane();
  registerPaneForTest('main', pane);
  registerPaneForTest('other', other);
  pane.replaceThread(threads[0]);
  other.replaceThread(threads[1]);
  const view = render(ProjectThreadList, { projectId: 'project', listKey: 'project', threads, groups: [group], pane });
  view.container.style.width = '360px';
  await settled(view.container);

  view.getByTestId('thread-group-row-expand').click();
  await tick();
  await sampleFocusedRow(view.container, 'alpha', 350);
  // The collapsed member leaves through an exit transition.
  await settled(view.container);
  expect(view.getByTestId('thread-group-row').getAttribute('data-expanded')).toBe('false');
  expect(view.getByTestId('thread-group-row-count').textContent?.trim()).toBe('2');
  expect([...getCollapsedGroups()]).toEqual(['group']);
  expect(JSON.parse(appStorageGet('sidebar:collapsedGroups')!)).toEqual(['group']);
  expect(view.container.querySelector('[data-sidebar-thread-id="beta"]')).toBeNull();
  // Nothing but the section divider (1px rule, 4px margin each side) sits
  // between the previewed member and the unpinned section below it.
  const activeRect = row(view.container, 'alpha').getBoundingClientRect();
  const divider = view.container.querySelector('[data-testid="thread-section-divider"]')!.getBoundingClientRect();
  expect(divider.top).toBeGreaterThanOrEqual(activeRect.bottom);
  expect(Math.abs(row(view.container, 'loose').getBoundingClientRect().top - activeRect.bottom)).toBeLessThanOrEqual(2 + 9);

  // Stream-driven tree rebuilds cannot override the saved collapse choice.
  projectTurnStarted('alpha', 'turn', 0, 0);
  touchThreadActivity('beta', 100);
  await settled(view.container);
  expect([...getCollapsedGroups()]).toEqual(['group']);
  expect(view.container.querySelectorAll('[data-group-member]')).toHaveLength(1);

  for (const focused of [other, pane, null, other]) {
    await view.rerender({ pane: focused });
    await settled(view.container);
    const members = [...view.container.querySelectorAll('[data-group-member] [data-sidebar-thread-id]')];
    expect(members.map(el => el.getAttribute('data-sidebar-thread-id'))).toEqual(focused ? [focused.threadId] : []);
    expect([...getCollapsedGroups()]).toEqual(['group']);
  }

  for (let repeat = 0; repeat < 2; repeat++) {
    view.getByTestId('thread-group-row-expand').click();
    await settled(view.container);
    expect(view.container.querySelectorAll('[data-group-member]')).toHaveLength(2);
    view.getByTestId('thread-group-row-expand').click();
    await settled(view.container);
    expect(view.container.querySelectorAll('[data-group-member]')).toHaveLength(1);
  }

  // Reverse an expansion before its entrance animation completes.
  view.getByTestId('thread-group-row-expand').click();
  await tick();
  await new Promise<void>(resolve => requestAnimationFrame(() => resolve()));
  view.getByTestId('thread-group-row-expand').click();
  await tick();
  await sampleFocusedRow(view.container, 'beta', 350);
  // The reversed member leaves through an exit transition, which a starved
  // page may not finish within the sample.
  await settled(view.container);
  expect(view.container.querySelectorAll('[data-group-member]')).toHaveLength(1);
  expect([...getCollapsedGroups()]).toEqual(['group']);
});

async function renderRevealedGroup(extra: Thread[] = []) {
  const threads = Array.from({ length: 12 }, (_, i) => thread('t' + i, {
    title: i === 0 ? 'Other' : 'Match', groupId: group.id, updatedAt: 100 - i,
  }));
  const pane = createThreadPane();
  registerPaneForTest('main', pane);
  const draft = thread('draft', { isDraft: true });
  const other = thread('active', { projectId: 'other' });
  pane.replaceThread(other);
  setBindingMock('ListProjects', async () => ['project', 'other'].map((id, index) => ({
    project: { id, name: id, path: '/tmp/' + id, archived: false, createdAt: 0, updatedAt: 0, sortPosition: index },
    threadCount: id === 'other' ? 1 : threads.length + 1 + extra.length, lastActive: 2 - index,
  })));
  setBindingMock('ListThreads', async () => [draft, ...threads, ...extra, other]);
  setBindingMock('ListThreadGroups', async () => [group]);
  await readSidebarCatalogs();
  const view = renderProjectsSection({ pane });
  const { container } = view;
  container.style.width = '322px';
  view.getByTestId('thread-group-show-more').click();
  await settled(container);
  expect(container.querySelectorAll('[data-group-member]')).toHaveLength(12);
  return view;
}

// Stop the real row animations as they start, before even a slow frame
// can run them to completion. Leave Svelte's zero-duration lead-in alone.
function pauseRows(container: HTMLElement): Animation[] {
  const animations: Animation[] = [];
  const animate = Element.prototype.animate;
  const spy = vi.spyOn(Element.prototype, 'animate').mockImplementation(function (this: Element, frames, options) {
    const animation = animate.call(this, frames, options);
    const isRow = this.role === 'presentation' || this.parentElement?.dataset.testid === 'sidebar-project-list';
    if (isRow && container.contains(this) && animation.effect?.getTiming().duration) {
      animation.pause();
      animation.currentTime = 0;
      animations.push(animation);
    }
    return animation;
  });
  onTestFinished(() => spy.mockRestore());
  return animations;
}

function seekMidpoint(animations: Animation[]): void {
  for (const animation of animations) animation.currentTime = Number(animation.effect!.getTiming().duration) / 2;
}

it('folds from one edge and carries the following threads and projects together', async () => {
  const view = await renderRevealedGroup([thread('loose')]);
  const { container } = view;
  const toggle = view.getByTestId('thread-group-row-expand');
  const y = (id: string) => row(container, id).getBoundingClientRect().top;
  const open = y('active');
  const spacing = open - y('loose');
  const first = y('t0');
  const animations = pauseRows(container);

  async function startFold() {
    const start = y('active');
    toggle.click();
    await tick();
    expect(y('active')).toBeCloseTo(start, 0);
    await waitFor(() => expect(animations).toHaveLength(13)); // 12 members and the footer
    expect(y('active')).toBeCloseTo(start, 0);
    return animations.splice(0);
  }

  for (const expanding of [false, true]) {
    const start = y('active');
    const fold = await startFold();
    seekMidpoint(fold);
    const midway = y('active');
    expect(y('t0')).toBeCloseTo(first, 0);
    expect(y('t1') - first).toBeCloseTo(row(container, 't0').getBoundingClientRect().height + 1, 0);
    expect(midway - y('loose')).toBeCloseTo(spacing, 0);
    for (const animation of fold) animation.finish();
    await settled(container);
    const end = y('active');
    expect(midway).toBeGreaterThan(Math.min(start, end) + 50);
    expect(midway).toBeLessThan(Math.max(start, end) - 50);
    expect(end - y('loose')).toBeCloseTo(spacing, 0);
    if (expanding) expect(end).toBeCloseTo(open, 0);
    else expect(container.querySelectorAll('[data-group-member]')).toHaveLength(0);
  }

  // Reverse a collapse while the edge is halfway through the group.
  seekMidpoint(await startFold());
  expect(y('active')).toBeLessThan(open - 50);
  const reverse = await startFold();
  for (const animation of reverse) animation.finish();
  await settled(container);
  expect(y('active')).toBeCloseTo(open, 0);
});

it('slides a thread and its project from their painted positions on the same activity update', async () => {
  const view = await renderRevealedGroup();
  const { container } = view;
  const top = (id: string) => row(container, id).getBoundingClientRect().top;
  const end = top('t0');
  syncThreadActivity('active', 250);
  await settled(container);
  const last = row(container, 't11');
  const start = top('t11');
  const other = top('active');
  expect(other).toBeLessThan(top('draft'));

  const animations = pauseRows(container);
  syncThreadActivity('t11', 500);
  await tick();
  expect(row(container, 't11')).toBe(last);
  expect(top('t11')).toBeCloseTo(start, 0);
  expect(top('active')).toBeCloseTo(other, 0);
  seekMidpoint(animations);
  expect(top('t11')).toBeGreaterThan(end);
  expect(top('t11')).toBeLessThan(start);
  expect(top('active')).toBeGreaterThan(other);
  for (const animation of animations) animation.finish();
  await settled(container);
  expect(top('t11')).toBeCloseTo(end, 0);
  expect(top('t11')).toBeLessThan(top('active'));
});

it('reverses a pin slide from the painted position and releases both rows', async () => {
  const threads = [thread('a', { updatedAt: 2 }), thread('b', { updatedAt: 1 })];
  const { container, rerender } = render(ProjectThreadList, {
    projectId: 'project', listKey: 'project', threads, groups: [], pane: createThreadPane(),
  });
  await settled(container);
  const rows = threads.map(t => row(container, t.id));
  const tops = () => rows.map(el => el.getBoundingClientRect().top);
  const start = tops();
  const animations = pauseRows(container);
  await rerender({ threads: [threads[0], { ...threads[1], pinnedAt: 1 }] });
  expect(animations).toHaveLength(2);
  seekMidpoint(animations);
  const middle = tops();
  const interrupted = animations.splice(0);

  await rerender({ threads });
  for (const animation of interrupted) expect(animation.effect).toBeNull();
  expect(animations).toHaveLength(2);
  for (const [i, y] of tops().entries()) expect(y).toBeCloseTo(middle[i], 0);
  for (const animation of animations) animation.finish();
  await settled(container);
  for (const [i, y] of tops().entries()) expect(y).toBeCloseTo(start[i], 0);
  for (const el of rows) expect(getComputedStyle(el.closest('[role=presentation]')!).transform).toBe('none');
});

it('places a reordered thread and folds immediately in low power mode', async () => {
  const view = await renderRevealedGroup();
  const { container } = view;
  getSettings().lowPowerMode = true;
  const first = row(container, 't0').getBoundingClientRect().top;
  touchThreadActivity('t11', 500);
  await tick();
  expect(row(container, 't11').getBoundingClientRect().top).toBeCloseTo(first, 0);
  view.getByTestId('thread-group-row-expand').click();
  await tick();
  expect(container.querySelectorAll('[data-group-member]')).toHaveLength(0);
});

it('collapses a revealed group when a preceding row returns during a filter exit', async () => {
  const view = await renderRevealedGroup();
  const { container } = view;
  const toggle = view.getByTestId('thread-group-row-expand');

  // Hold the draft's exit until the first member has finished leaving.
  // Svelte keeps both mounted until the whole batch of exits has finished.
  const preceding = row(container, 'draft');
  const draftWrapper = preceding.closest<HTMLElement>('[role="presentation"]')!;
  const memberWrapper = row(container, 't0').closest<HTMLElement>('[role="presentation"]')!;
  const started = new Promise<void>(resolve => {
    draftWrapper.addEventListener('outrostart', () => resolve(), { once: true });
  });
  const finished = new Promise<void>(resolve => {
    memberWrapper.addEventListener('outroend', () => resolve(), { once: true });
  });
  setThreadFilterQuery('Match');
  await started;
  draftWrapper.getAnimations()[0].pause();
  await finished;
  expect(memberWrapper.isConnected).toBe(true);

  // Clearing the filter and collapsing together keeps the draft and
  // removes every group member, including those after the completed exit.
  setThreadFilterQuery('');
  toggle.click();
  await settled(container);
  expect(view.getByTestId('thread-group-row').getAttribute('data-expanded')).toBe('false');
  expect(row(container, 'draft')).toBe(preceding);
  expect(container.querySelectorAll('[data-group-member]')).toHaveLength(0);
  expect(view.queryByTestId('thread-group-show-less')).toBeNull();

  toggle.click();
  await settled(container);
  expect(container.querySelectorAll('[data-group-member]')).toHaveLength(12);
  view.getByTestId('thread-group-show-less').click();
  await settled(container);
  expect(container.querySelectorAll('[data-group-member]')).toHaveLength(8);
  expect(view.getByTestId('thread-group-show-more').textContent).toContain('Show 4 More');
});

// At 100% and at 200% Interface scale (a 32px root): the pins, the glyphs
// and the gutters that hold them all scale together.
it.each([16, 32])('aligns the group chevron with top-level pins and member pins with the folder glyph (%ipx root)', async (rootPx) => {
  document.documentElement.style.fontSize = `${rootPx}px`;
  onTestFinished(() => {
    document.documentElement.style.fontSize = '';
  });
  const threads = [
    thread('member', { groupId: group.id, pinnedAt: 1 }),
    thread('plain-member', { groupId: group.id }),
    thread('loose', { pinnedAt: 1 }),
    // Running: a status dot between the pin and the title.
    thread('busy-member', { groupId: group.id, pinnedAt: 1 }),
    thread('busy', { pinnedAt: 1 }),
  ];
  const view = render(ProjectThreadList, { projectId: 'project', listKey: 'project', threads, groups: [group], pane: createThreadPane() });
  view.container.style.width = `${360 * (rootPx / 16)}px`;
  projectTurnStarted('busy', 'turn', 0, 0);
  projectTurnStarted('busy-member', 'turn', 0, 0);
  await settled(view.container);

  const centre = (el: Element) => { const r = el.getBoundingClientRect(); return r.left + r.width / 2; };
  const pinOf = (id: string) => row(view.container, id).querySelector('[data-testid="thread-row-pin"]')!;
  const chevron = view.getByTestId('thread-group-row-expand');
  const folder = view.getByTestId('thread-group-row-folder');

  // The group chevron sits on the top-level pin column.
  expect(Math.abs(centre(chevron) - centre(pinOf('loose')))).toBeLessThanOrEqual(1);
  // A member's pin sits under the group's folder glyph.
  expect(Math.abs(centre(pinOf('member')) - centre(folder))).toBeLessThanOrEqual(1);
  // The member rail drops from the chevron's centre.
  const railX = view.container.querySelector<HTMLElement>('[data-group-member]')!.getBoundingClientRect().left;
  expect(Math.abs(railX - centre(chevron))).toBeLessThanOrEqual(1);
  // A member's title lines up with the group name.
  const titleLeft = (id: string) => row(view.container, id).querySelector('[data-testid="thread-row-title"]')!.getBoundingClientRect().left;
  const groupName = view.getByTestId('thread-group-row-name').getBoundingClientRect();
  expect(Math.abs(titleLeft('plain-member') - groupName.left)).toBeLessThanOrEqual(1);
  expect(Math.abs(titleLeft('member') - groupName.left)).toBeLessThanOrEqual(1);
  // A pin never reaches the status dot or the title beside it.
  for (const id of ['loose', 'member']) {
    expect(pinOf(id).getBoundingClientRect().right, `${id} pin against its title`).toBeLessThanOrEqual(titleLeft(id));
  }
  for (const id of ['busy', 'busy-member']) {
    const dot = row(view.container, id).querySelector('[data-testid="thread-row-status-dot"]')!;
    expect(pinOf(id).getBoundingClientRect().right, `${id} pin against its status dot`).toBeLessThanOrEqual(dot.getBoundingClientRect().left);
  }
});

// An assistant is one row (docs/specs/standing-agents.md, "Sidebar"): its
// glyph in the pin's column, its title where any title starts, and its state
// and projects lines under the title.
describe('assistant rows', () => {
  beforeEach(() => {
    setBindingMock('ListThreadWakes', async () => ({ rows: [], moreReminders: false }));
  });

  const centre = (el: Element) => { const r = el.getBoundingClientRect(); return r.left + r.width / 2; };
  const fromRow = (container: HTMLElement, id: string, x: number) => x - row(container, id).getBoundingClientRect().left;

  it.each([false, true])('puts the glyph in the pin column and the lines under the title (compact=%s)', async (compact) => {
    await page.viewport(compact ? 390 : 800, 700);
    setCompactLayoutForTest(compact);
    setBindingMock('ListProjects', async () => [
      { project: { id: 'p-a', path: '/repo/a', name: 'Alpha', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false }, threadCount: 0 },
      { project: { id: 'p-b', path: '/repo/b', name: 'Beta', sortPosition: 1, createdAt: 0, updatedAt: 0, archived: false }, threadCount: 0 },
    ]);
    await readSidebarCatalogs();
    const agent = thread('agent', { agentId: 'agent', projectId: '', agentProjectIds: ['p-a', 'p-b'], updatedAt: 5 });
    const loose = thread('loose', { pinnedAt: 1 });
    replaceAllThreads([agent, loose]);
    setBindingMock('ListThreadWakes', async (threadId: unknown) => ({
      moreReminders: false,
      rows: threadId === 'agent' ? [{
        id: 'w1', kind: 'loop', label: 'board check', state: 'armed',
        intervalSeconds: 900, nextAt: Date.now() + 12 * 60_000, missed: 1,
      }] : [],
    }));
    const props = (assistant: Thread) => ({ assistants: [assistant], pane: createThreadPane(), searching: false });
    const view = render(AssistantsSection, props(agent));
    view.container.style.width = '360px';
    const plain = render(ProjectThreadList, { projectId: 'project', listKey: 'project', threads: [loose], groups: [], pane: createThreadPane() });
    plain.container.style.width = '360px';
    await waitFor(() => expect(view.queryByTestId('thread-row-agent-state')).not.toBeNull());
    await settled(view.container);

    const assistantRow = row(view.container, 'agent');
    expect(view.container.querySelectorAll('[data-sidebar-thread-id]')).toHaveLength(1);
    expect(assistantRow.querySelector('[data-testid="thread-row-pin"]')).toBeNull();
    const glyph = assistantRow.querySelector('[data-testid="thread-row-agent-icon"]')!;
    const pin = row(plain.container, 'loose').querySelector('[data-testid="thread-row-pin"]')!;
    expect(Math.abs(fromRow(view.container, 'agent', centre(glyph)) - fromRow(plain.container, 'loose', centre(pin)))).toBeLessThanOrEqual(1);
    const titleLeft = (container: HTMLElement, id: string) =>
      row(container, id).querySelector('[data-testid="thread-row-title"]')!.getBoundingClientRect().left;
    expect(Math.abs(fromRow(view.container, 'agent', titleLeft(view.container, 'agent')) - fromRow(plain.container, 'loose', titleLeft(plain.container, 'loose')))).toBeLessThanOrEqual(1);

    const line = view.getByTestId('thread-row-agent-state');
    expect(line.textContent?.trim()).toBe('loop board check · next 12m · 1 missed');
    const projects = view.getByTestId('thread-row-agent-projects');
    expect(projects.textContent?.trim()).toBe('Alpha, Beta');
    for (const el of [line, projects]) {
      expect(Math.abs(el.querySelector('span')!.getBoundingClientRect().left - titleLeft(view.container, 'agent'))).toBeLessThanOrEqual(1);
    }
    plain.unmount();

    await view.rerender(props({ ...agent, agentAllProjects: true, agentProjectIds: [] }));
    await settled(view.container);
    expect(view.getByTestId('thread-row-agent-projects').textContent?.trim()).toBe('All projects');
    await view.rerender(props({ ...agent, agentProjectIds: [] }));
    await settled(view.container);
    expect(view.getByTestId('thread-row-agent-projects').textContent?.trim()).toBe('No projects');
  });
});

// A row's worker count and needs-you badge sit between its title and its
// time, on the title's line, at every density.
describe('worker counts', () => {
  beforeEach(() => {
    setBindingMock('ListThreadWakes', async () => ({ rows: [], moreReminders: false }));
  });

  it.each([false, true])('fit between the title and the time without overlapping either (compact=%s)', async (compact) => {
    await page.viewport(compact ? 390 : 800, 700);
    setCompactLayoutForTest(compact);
    const spawner = thread('spawner', { title: 'A spawner with a title long enough to be cut short', updatedAt: 5 });
    replaceAllThreads([spawner]);
    setBindingMock('ListThreadWorkerSummaries', async () => ({ summaries: [{ threadId: 'spawner', open: 12, needYou: 3 }], next: '' }));
    await refreshThreadWorkerSummaries();
    const view = render(ProjectThreadList, { projectId: 'project', listKey: 'project', threads: [spawner], groups: [], pane: createThreadPane() });
    view.container.style.width = '300px';
    await settled(view.container);

    const rowRect = row(view.container, 'spawner').getBoundingClientRect();
    const title = view.getByTestId('thread-row-title').getBoundingClientRect();
    const badge = view.getByTestId('thread-row-workers-need-you').getBoundingClientRect();
    const count = view.getByTestId('thread-row-workers').getBoundingClientRect();
    const time = view.getByTestId('thread-row-time').getBoundingClientRect();
    expect(title.right).toBeLessThanOrEqual(badge.left);
    expect(badge.right).toBeLessThanOrEqual(count.left);
    expect(count.right).toBeLessThanOrEqual(time.left);
    expect(time.right).toBeLessThanOrEqual(rowRect.right);
    // One line: each sits on the title's centre line.
    const middle = (r: DOMRect) => r.top + r.height / 2;
    for (const r of [badge, count]) expect(Math.abs(middle(r) - middle(title))).toBeLessThanOrEqual(1);
  });
});
