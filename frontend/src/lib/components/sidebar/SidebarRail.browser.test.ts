// The collapsed rail and the peeks its tiles open, in real Chromium: what
// the tiles say, where a peek sits, and what does and does not close it.
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { page, userEvent } from 'vitest/browser';
import { tick } from 'svelte';
import '../../../app.css';
import { installMacWindowChrome } from '../../native/macWindowChrome.svelte';
import Sidebar from './Sidebar.svelte';
import { PEEK_LEAVE_GRACE_MS, PEEK_OPEN_DWELL_MS, PEEK_SWITCH_DWELL_MS } from '../../pageTiming';
import type { Project, ProjectWithCounts, Thread } from '../../types/models';
import { listCatalogTreesForTest, loadSidebarCatalogs } from '../../stores/sidebarCatalogs';
import { removeProjectLocal } from '../../stores/projects.svelte';
import { entryRecordForTest, setEntryExpanded } from '../../stores/sidebarEntryContinuity.svelte';
import {
  closeSidebarPeek,
  getSidebarPeek,
  jumpSidebarRailTile,
  openSidebarPeek,
  setSidebarWidth,
  sidebarPresentation,
  stepSidebarRailCursor,
  stepSidebarRailTile,
  toggleSidebarCollapsed,
} from '../../stores/sidebarLayout.svelte';
import {
  getSidebarCursorThreadId,
  isSidebarCursorActivatable,
  isSidebarCursorShown,
} from '../../stores/sidebarCursor.svelte';
import { isGroupExpanded, toggleGroup } from '../../stores/sidebar.svelte';
import { setAppShellWidth } from '../../stores/layoutMetrics.svelte';
import { projectIcon } from '../../stores/projectIcons.svelte';
import { setProjectSortMode } from '../../stores/sidebar.svelte';
import { projectTurnStarted, setThreadStatus } from '../../stores/threadStatuses.svelte';
import { createPane, destroyPane } from '../../stores/panes.svelte';
import { setThreadFilterQuery } from '../../stores/threadFilter.svelte';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { airspaceIntersects, airspaceSurfaces, onAirspaceChange, registerAirspaceSurface } from '../../utils/paneAirspace.svelte';
import { resetKeybindingsStore, setKeybindingsForTest } from '../../stores/keybindings.svelte';
import { portalToBodyAnchored } from '../../utils/popoverOwnership';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import type { ThreadPane } from '../../stores/thread.svelte';
import { createThreadPane } from '../../../test/helpers/paneFactory';
import { makeSettings } from '../../../test/helpers/settings';
import { refreshThreadWorkerSummaries } from '../../stores/threadWorkerSummaries.svelte';

function project(id: string, sortPosition: number): ProjectWithCounts {
  const row = { id, path: `/tmp/${id}`, name: id, sortPosition, createdAt: 0, updatedAt: 0, archived: false } as Project;
  return { project: row, threadCount: 1, lastActive: 0 };
}

function thread(id: string, projectId: string): Thread {
  return {
    id, projectId, title: `Thread ${id}`, provider: 'claude', workspacePath: '/tmp/ws', projectPath: '/tmp/ws',
    mode: 'chat', model: 'claude-sonnet-4-6', createdAt: 0, updatedAt: 0, archived: false,
  };
}

let shell: HTMLDivElement;
let paneArea: HTMLDivElement;

beforeEach(async () => {
  await page.viewport(1400, 800);
  setBindingMock('ListRecentTurns', async () => []);
  shell = document.createElement('div');
  shell.style.cssText = 'position:fixed;inset:0;display:flex';
  paneArea = document.createElement('div');
  paneArea.style.cssText = 'flex:1;height:100%';
  document.body.append(shell);
  onTestFinished(() => shell.remove());
  setSidebarWidth(300);
  setProjectSortMode('manual');
  toggleSidebarCollapsed();
});

async function mount(names: string[], pane: ThreadPane | null = null): Promise<HTMLElement> {
  setBindingMock('ListProjects', async () => names.map(project));
  setBindingMock('ListThreads', async () => names.map((name) => thread(`t-${name}`, name)));
  await loadSidebarCatalogs();
  listCatalogTreesForTest();
  render(Sidebar, { target: shell, props: { pane, onOpenSettings: () => {} } });
  shell.append(paneArea);
  await tick();
  return shell.querySelector<HTMLElement>('[data-testid="sidebar-rail"]')!;
}

const tile = (name: string): HTMLElement => shell.querySelector<HTMLElement>(`[data-testid="sidebar-rail-project"][data-project-id="${name}"]`)!;
const peekEl = (): HTMLElement | null => shell.querySelector<HTMLElement>('[data-testid="sidebar-peek"]');

/** A real press: the pointer events a click brings with it. */
async function press(el: HTMLElement): Promise<void> {
  await page.elementLocator(el).click();
  await tick();
}

async function openPeek(name: string): Promise<HTMLElement> {
  await press(tile(name));
  const panel = peekEl();
  expect(panel).not.toBeNull();
  // Its entrance is over: what is measured is where it rests.
  await waitFor(() => expect(getComputedStyle(panel!).opacity).toBe('1'));
  return panel!;
}

describe('rail tiles', () => {
  it('stands for each listed project, in order, whatever the hidden search holds', async () => {
    setThreadFilterQuery('nothing matches this');
    const rail = await mount(['agent-overflow', 'acme-app-web', 'dotfiles']);
    const tiles = [...rail.querySelectorAll<HTMLElement>('[data-testid="sidebar-rail-project"]')];
    expect(tiles.map((el) => el.title)).toEqual(['agent-overflow', 'acme-app-web', 'dotfiles']);
    expect(tiles.map((el) => el.textContent?.trim())).toEqual(['AO', 'AW', 'DO']);
    expect(rail.getBoundingClientRect().width).toBe(48);
    for (const el of tiles) {
      const box = el.getBoundingClientRect();
      expect([box.width, box.height]).toEqual([32, 32]);
    }
    // The search that is in force everywhere else is named where it opens.
    expect(rail.querySelector('[data-testid="sidebar-rail-search"]')!.getAttribute('title')).toContain('nothing matches this');
  });

  it('says what its threads are doing, separates waiting counts from activity, and marks focused vs secondary panes', async () => {
    const pane = createThreadPane();
    setBindingMock('SwitchThread', async (id: string) => thread(id, id.slice(2)));
    const rail = await mount(['one', 'two', 'three'], pane);
    expect(tile('one').getAttribute('aria-current')).toBeNull();
    expect(tile('one').querySelector('[data-testid="sidebar-rail-need-you"]')).toBeNull();

    // Waiting on approval (plus a blocked worker) goes to the top-right count;
    // running stays in the bottom-right dot without being masked.
    projectTurnStarted('t-one', 'turn', 0, 0);
    setBindingMock('ListThreadWorkerSummaries', async () => ({
      summaries: [{ threadId: 't-two', open: 2, background: 0, needYou: 2, needYouIds: ['w-a', 'w-b'] }],
      next: '',
    }));
    await refreshThreadWorkerSummaries();
    await pane.switchThread(thread('t-two', 'two'));
    await tick();
    expect(tile('two').querySelector('[data-testid="sidebar-rail-need-you"]')?.textContent).toBe('2');
    setThreadStatus('t-two', 'pending-approval');
    const secondary = createPane('secondary');
    onTestFinished(() => destroyPane('secondary'));
    await secondary.switchThread(thread('t-three', 'three'));
    await tick();

    expect(tile('one').title).toMatch(/^one · ./);
    expect(tile('one').querySelector('[data-testid="sidebar-rail-status-dot"]')!.getAttribute('data-status')).toBe('running');
    expect(tile('one').querySelector('[data-testid="sidebar-rail-need-you"]')).toBeNull();

    expect(tile('two').getAttribute('aria-current')).toBe('true');
    expect(tile('two').parentElement!.querySelector('[data-testid="sidebar-rail-active-pill"]')).not.toBeNull();
    expect(tile('two').querySelector('[data-testid="sidebar-rail-need-you"]')?.textContent).toBe('3');
    // The waiting thread is counted top-right, not duplicated in the bottom-right dot.
    expect(tile('two').querySelector('[data-testid="sidebar-rail-status-dot"]')).toBeNull();

    // Open in another pane (not focused) shows the muted tick; closing removes it.
    expect(tile('three').parentElement!.querySelector('[data-testid="sidebar-rail-open-tick"]')).not.toBeNull();
    destroyPane('secondary');
    await tick();
    expect(tile('three').parentElement!.querySelector('[data-testid="sidebar-rail-open-tick"]')).toBeNull();
    expect(rail.querySelector('[data-testid="sidebar-rail-active-pill"]')).not.toBeNull();
  });

  it('deduplicates a same-project standalone worker in the tile waiting count (1 then 0 after answering)', async () => {
    setBindingMock('ListProjects', async () => [project('one', 0)]);
    setBindingMock('ListThreads', async () => [thread('t-parent', 'one'), thread('t-worker', 'one')]);
    setBindingMock('ListThreadWorkerSummaries', async () => ({
      summaries: [{ threadId: 't-parent', open: 1, background: 0, needYou: 1, needYouIds: ['t-worker'] }],
      next: '',
    }));
    await loadSidebarCatalogs();
    listCatalogTreesForTest();
    setThreadStatus('t-worker', 'pending-approval');
    await refreshThreadWorkerSummaries();
    render(Sidebar, { target: shell, props: { pane: null, onOpenSettings: () => {} } });
    shell.append(paneArea);
    await tick();

    // Both t-worker (listed) and t-parent's summary name t-worker: count is 1, not 2.
    expect(tile('one').querySelector('[data-testid="sidebar-rail-need-you"]')?.textContent).toBe('1');
    // Inactive tile badge still renders at full opacity (dimming stays on the mark).
    expect(getComputedStyle(tile('one')).opacity).toBe('1');
    expect(getComputedStyle(tile('one').querySelector('[data-testid="sidebar-rail-need-you"]')!).opacity).toBe('1');

    // Answering clears both the worker's pending status and the parent summary.
    setThreadStatus('t-worker', 'idle');
    setBindingMock('ListThreadWorkerSummaries', async () => ({ summaries: [], next: '' }));
    await refreshThreadWorkerSummaries();
    await tick();
    expect(tile('one').querySelector('[data-testid="sidebar-rail-need-you"]')).toBeNull();
  });

  it('passing across a tile without dwelling opens nothing', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    onTestFinished(() => { vi.useRealTimers(); });
    const rail = await mount(['one']);
    await page.elementLocator(tile('one')).hover();
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 1);
    await page.elementLocator(rail.querySelector<HTMLElement>('[data-testid="sidebar-rail-projects"]')!).hover();
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 2);
    await tick();
    expect(sidebarPresentation()).toBe('rail');
  });

  it('scrolls when they do not fit, fades the edge with more past it, and brings the open project into view', async () => {
    const names = Array.from({ length: 40 }, (_, i) => `project-${i}`);
    const pane = createThreadPane();
    const last = thread('t-project-39', 'project-39');
    setBindingMock('SwitchThread', async () => last);
    const rail = await mount(names, pane);
    const fades = () => ['start', 'end'].filter((edge) => rail.querySelector(`[data-testid="sidebar-rail-fade-${edge}"]`));
    await waitFor(() => expect(fades()).toEqual(['end']));
    const scroller = rail.querySelector<HTMLElement>('[data-testid="sidebar-rail-projects"]')!;
    expect(scroller.scrollHeight).toBeGreaterThan(scroller.clientHeight);
    // The rest of the rail keeps its place.
    expect(rail.querySelector('[data-testid="sidebar-rail-settings"]')!.getBoundingClientRect().bottom).toBeLessThanOrEqual(800);
    await pane.switchThread(last);
    await waitFor(() => {
      const box = tile('project-39').getBoundingClientRect();
      const view = scroller.getBoundingClientRect();
      expect(box.top).toBeGreaterThanOrEqual(view.top);
      expect(box.bottom).toBeLessThanOrEqual(view.bottom);
    });
    await waitFor(() => expect(fades()).toEqual(['start']));
  });
});

describe('a peek at one project', () => {
  it('opens beside the rail with the project open and nothing else, over panes that do not move', async () => {
    setEntryExpanded('two', false);
    const rail = await mount(['one', 'two']);
    const before = paneArea.getBoundingClientRect();
    const panel = await openPeek('two');
    expect(tile('two').getAttribute('aria-expanded')).toBe('true');
    const box = panel.getBoundingClientRect();
    expect(box.left).toBe(rail.getBoundingClientRect().right + 8);
    expect(box.width).toBe(300);
    expect(box.height).toBeLessThan(400);
    const tileRect = tile('two').getBoundingClientRect();
    const headerRect = panel.querySelector<HTMLElement>('[data-sidebar-motion-anchor]')!.getBoundingClientRect();
    expect(Math.abs((headerRect.top + headerRect.height / 2) - (tileRect.top + tileRect.height / 2))).toBeLessThanOrEqual(2);
    expect(getComputedStyle(panel.querySelector<HTMLElement>('[data-testid="project-item-new-thread"]')!).opacity).toBe('1');
    expect(paneArea.getBoundingClientRect()).toEqual(before);
    expect([...panel.querySelectorAll('[data-testid="project-item"]')].map((el) => el.getAttribute('data-project-id'))).toEqual(['two']);
    expect(panel.querySelector('[data-sidebar-thread-id="t-two"]')).not.toBeNull();
    for (const absent of ['sidebar-search-button', 'sidebar-thread-search', 'sidebar-tools-row', 'sidebar-settings-button', 'project-item-chevron', 'sidebar-sort-icon']) {
      expect(panel.querySelector(`[data-testid="${absent}"]`), absent).toBeNull();
    }
    // Open here is not unfolded there, and its header folds nothing.
    await press(panel.querySelector<HTMLElement>('[data-testid="project-item-label"]')!);
    expect(panel.querySelector('[data-sidebar-thread-id="t-two"]')).not.toBeNull();
    expect(entryRecordForTest('two').expanded).toBe(false);
  });

  it('occludes a native view where it rests, wherever its tile put it', async () => {
    await mount(Array.from({ length: 16 }, (_, i) => `p${i}`));
    const strip = (top: number) => ({ left: 100, right: 200, top, bottom: top + 20 });
    await openPeek('p0');
    expect(airspaceSurfaces()).toHaveLength(0);
    expect(airspaceIntersects(strip(100))).toBe(true);
    // Moved to a tile lower down, the same size: views are told, and judged
    // where it is now.
    let coveredWhenTold: boolean | null = null;
    onTestFinished(onAirspaceChange(() => { coveredWhenTold = airspaceIntersects(strip(60)); }));
    const panel = await openPeek('p15');
    expect(coveredWhenTold).toBe(false);
    const box = panel.getBoundingClientRect();
    expect(Math.round(box.bottom)).toBe(Math.round(tile('p15').getBoundingClientRect().bottom));
    expect(airspaceIntersects(strip(box.top + 5))).toBe(true);
    expect(airspaceIntersects(strip(60))).toBe(false);
    closeSidebarPeek();
    await tick();
    expect(airspaceIntersects(strip(box.top + 5))).toBe(false);
  });

  it('opens on tile hover after dwell without stealing focus, bridges to the card, switches on dwell, and closes on leave', async () => {
    await mount(['one', 'two']);
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    onTestFinished(() => { vi.useRealTimers(); });

    const outside = document.createElement('button');
    paneArea.append(outside);
    outside.focus();

    const one = tile('one');
    const two = tile('two');
    // Leaving before the open dwell opens nothing.
    one.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 1);
    one.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 2);
    await tick();
    expect(peekEl()).toBeNull();

    // Hovering through the open dwell opens the card without moving focus, and hides the duplicate tooltip.
    expect(one.getAttribute('title')).toBeTruthy();
    one.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    await tick();
    const panel = peekEl()!;
    expect(panel).not.toBeNull();
    expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'one' });
    expect(document.activeElement).toBe(outside);
    expect(one.getAttribute('title')).toBeNull();

    // Moving from tile one across tile two diagonally into card one cancels the switch dwell and keeps card one.
    one.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    two.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_SWITCH_DWELL_MS - 1);
    two.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    panel.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse' }));
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 2);
    await tick();
    expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'one' });

    // Resting on tile two switches after PEEK_SWITCH_DWELL_MS.
    panel.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    two.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_SWITCH_DWELL_MS);
    await tick();
    expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'two' });
    expect(peekEl()).toBe(panel);

    // Clicking a hover-opened tile promotes and pins it (leaving and hovering
    // another tile do not close or switch it); clicking again closes it.
    two.click();
    await tick();
    expect(peekEl()).toBe(panel);
    expect(document.activeElement).toBe(panel);
    two.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    one.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 2);
    await tick();
    expect(peekEl()).toBe(panel);
    expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'two' });
    one.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    two.click();
    await tick();
    expect(peekEl()).toBeNull();

    // Leaving 140ms after hover-open still gets the full leave grace to cross the gap into the card.
    one.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    await tick();
    const bridged = peekEl()!;
    expect(bridged).not.toBeNull();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS - 10);
    one.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    vi.advanceTimersByTime(30);
    bridged.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse' }));
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 2);
    await tick();
    expect(peekEl()).toBe(bridged);
    bridged.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(peekEl()).toBeNull();
  });

  it('cancels initial dwell on window blur and ignores a tile removed mid-dwell', async () => {
    await mount(['one', 'two']);
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    onTestFinished(() => { vi.useRealTimers(); });

    tile('one').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 10);
    window.dispatchEvent(new Event('blur'));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 2);
    await tick();
    expect(peekEl()).toBeNull();

    // Removing the hovered project before dwell expires must not throw or open a peek.
    tile('one').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 10);
    removeProjectLocal('one');
    await tick();
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    await tick();
    expect(peekEl()).toBeNull();
  });

  it('New Group from a tile menu keeps its card pinned across a slow RPC until rename focuses', async () => {
    await mount(['one', 'two']);
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    onTestFinished(() => { vi.useRealTimers(); });

    let resolveCreate!: (group: { id: string; projectId: string; name: string; createdAt: number; updatedAt: number }) => void;
    setBindingMock('CreateThreadGroup', () => new Promise((resolve) => { resolveCreate = resolve; }));

    const findNewGroupItem = (): HTMLElement => {
      const item = Array.from(document.querySelectorAll<HTMLElement>('[role="menuitem"]'))
        .find((el) => el.textContent?.includes('New Group'));
      expect(item).toBeTruthy();
      return item!;
    };

    tile('one').dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }));
    await tick();
    findNewGroupItem().click();
    await tick();
    const panel = peekEl()!;
    expect(panel).not.toBeNull();

    // Past 3× the leave grace with the pointer outside (and hovering another
    // tile): the pinned card stays mounted on project one.
    tile('two').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 3);
    await tick();
    expect(peekEl()).toBe(panel);
    expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'one' });

    resolveCreate({ id: 'g-slow', projectId: 'one', name: 'New Group', createdAt: 1, updatedAt: 1 });
    await tick();
    await new Promise((resolve) => { requestAnimationFrame(() => requestAnimationFrame(resolve)); });
    const input = panel.querySelector<HTMLInputElement>('input[aria-label="Rename Group"]');
    expect(input).not.toBeNull();
    expect(document.activeElement).toBe(input);
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 2);
    await tick();
    expect(peekEl()).toBe(panel);
  });

  it('New Group from inside a hover-opened card holds it across a slow RPC until rename focuses, and releases on failure', async () => {
    await mount(['one', 'two']);
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    onTestFinished(() => { vi.useRealTimers(); });

    let resolveCreate!: (group: { id: string; projectId: string; name: string; createdAt: number; updatedAt: number }) => void;
    setBindingMock('CreateThreadGroup', () => new Promise((resolve) => { resolveCreate = resolve; }));

    // Open project one purely by hover, move into the card, click its header
    // New Group button, then move the pointer out onto the panes and over tile two.
    tile('one').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    await tick();
    const panel = peekEl()!;
    expect(panel).not.toBeNull();
    tile('one').dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    panel.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    panel.querySelector<HTMLButtonElement>('[data-testid="project-item-new-group"]')!.click();
    panel.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    tile('two').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    await tick();

    // Past 3× the leave grace: the hold keeps card one open and blocks switching to two.
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 3);
    await tick();
    expect(peekEl()).toBe(panel);
    expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'one' });
    tile('two').dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));

    // Resolve the RPC and let both the row's rename focus and the rAF hold release run.
    resolveCreate({ id: 'g-hover', projectId: 'one', name: 'New Group', createdAt: 1, updatedAt: 1 });
    await tick();
    await new Promise((resolve) => { requestAnimationFrame(() => requestAnimationFrame(() => requestAnimationFrame(resolve))); });
    const input = panel.querySelector<HTMLInputElement>('input[aria-label="Rename Group"]');
    expect(input).not.toBeNull();
    expect(document.activeElement).toBe(input);
    // Focus in the rename input continues holding the card after the RPC hold has released.
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 2);
    await tick();
    expect(peekEl()).toBe(panel);

    // On failure inside a hover-opened card, the hold releases and the card closes after grace.
    closeSidebarPeek();
    await tick();
    let rejectCreate!: (err: Error) => void;
    setBindingMock('CreateThreadGroup', () => new Promise((_resolve, reject) => { rejectCreate = reject; }));
    tile('one').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    await tick();
    const failingPanel = peekEl()!;
    expect(failingPanel).not.toBeNull();
    tile('one').dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    failingPanel.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    failingPanel.querySelector<HTMLButtonElement>('[data-testid="project-item-new-group"]')!.click();
    failingPanel.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    await tick();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 2);
    await tick();
    expect(peekEl()).toBe(failingPanel);
    rejectCreate(new Error('backend offline'));
    await tick();
    await Promise.resolve();
    await tick();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(peekEl()).toBeNull();
  });

  it('dismissing a hover card during a slow New Group releases hover suppression and skips the stale rename', async () => {
    await mount(['one', 'two']);
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    onTestFinished(() => { vi.useRealTimers(); });

    const composer = document.createElement('textarea');
    paneArea.append(composer);

    let resolveCreate!: (group: { id: string; projectId: string; name: string; createdAt: number; updatedAt: number }) => void;
    setBindingMock('CreateThreadGroup', () => new Promise((resolve) => { resolveCreate = resolve; }));

    // Hover project one, start New Group, then click outside on the composer.
    tile('one').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    await tick();
    const panel = peekEl()!;
    expect(panel).not.toBeNull();
    tile('one').dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    panel.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    panel.querySelector<HTMLButtonElement>('[data-testid="project-item-new-group"]')!.click();
    panel.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    composer.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, pointerType: 'mouse' }));
    composer.focus();
    await tick();
    expect(peekEl()).toBeNull();
    expect(document.activeElement).toBe(composer);

    // Before the RPC resolves, hovering project two must not be blocked by the dismissed card's hold.
    tile('two').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    await tick();
    expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'two' });
    tile('two').dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(peekEl()).toBeNull();

    // Now the RPC resolves: the group reconciles into project one, but hovering
    // project one later must not open a stale rename input or steal composer focus.
    resolveCreate({ id: 'g-dismissed', projectId: 'one', name: 'New Group', createdAt: 1, updatedAt: 1 });
    await tick();
    await Promise.resolve();
    tile('one').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    await tick();
    await new Promise((resolve) => { requestAnimationFrame(() => requestAnimationFrame(resolve)); });
    const reopened = peekEl()!;
    expect(reopened).not.toBeNull();
    expect(reopened.textContent).toContain('New Group');
    expect(reopened.querySelector('input[aria-label="Rename Group"]')).toBeNull();
    expect(document.activeElement).toBe(composer);
  });

  it('hovering another tile does not switch away while a dialog is open in a hover-opened card or a tile menu is open', async () => {
    await mount(['one', 'two']);
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    onTestFinished(() => { vi.useRealTimers(); });

    // Open by hover so the dialog itself is what blocks switching.
    tile('one').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    await tick();
    const panel = peekEl()!;
    expect(panel).not.toBeNull();
    const dialog = document.createElement('div');
    dialog.setAttribute('data-modal-host', '');
    panel.querySelector('[data-testid="sidebar-sections"]')!.append(dialog);
    portalToBodyAnchored(dialog);
    tile('one').dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
    tile('two').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 2);
    await tick();
    expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'one' });
    dialog.remove();

    // Right-clicking a rail tile cancels a pending hover dwell and suppresses hover while the menu is open.
    closeSidebarPeek();
    await tick();
    tile('two').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    tile('one').dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 2);
    await tick();
    expect(peekEl()).toBeNull();
    tile('two').dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse', buttons: 0 }));
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 2);
    await tick();
    expect(peekEl()).toBeNull();
  });

  it('keeps the docked sidebar, rail, and mac corner on surface-0 while elevating the floating peek card on surface-1', async () => {
    vi.stubGlobal('__aoMacWindowChrome', { fullscreen: false });
    onTestFinished(installMacWindowChrome());

    const rail = await mount(['one']);
    const corner = shell.querySelector<HTMLElement>('[data-testid="mac-sidebar-corner"]')!;
    const surface0 = getComputedStyle(document.documentElement).getPropertyValue('--color-surface-0').trim();
    const probe = document.createElement('div');
    probe.style.cssText = 'position:fixed;background:var(--color-surface-0);color:var(--color-surface-1)';
    document.body.append(probe);
    onTestFinished(() => probe.remove());
    const resolvedSurface0 = getComputedStyle(probe).backgroundColor;
    const resolvedSurface1 = getComputedStyle(probe).color;
    expect(surface0).toBeTruthy();
    expect(resolvedSurface0).not.toBe(resolvedSurface1);

    expect(getComputedStyle(rail).backgroundColor).toBe('rgba(0, 0, 0, 0)');
    expect(getComputedStyle(corner).backgroundColor).toBe(resolvedSurface0);

    const panel = await openPeek('one');
    expect(getComputedStyle(panel).backgroundColor).toBe(resolvedSurface1);

    closeSidebarPeek();
    toggleSidebarCollapsed();
    await tick();
    const docked = shell.querySelector<HTMLElement>('[data-testid="sidebar"]')!;
    expect(getComputedStyle(docked).backgroundColor).toBe('rgba(0, 0, 0, 0)');
  });

  it('a press outside closes it, but not one a menu or dialog it opened takes', async () => {
    await mount(['one']);
    const panel = await openPeek('one');
    const dialog = document.createElement('div');
    dialog.setAttribute('data-modal-host', '');
    dialog.style.cssText = 'position:fixed;right:0;top:0;width:100px;height:100px;z-index:90';
    panel.querySelector('[data-testid="sidebar-sections"]')!.append(dialog);
    portalToBodyAnchored(dialog);
    await press(dialog);
    window.dispatchEvent(new Event('blur'));
    await tick();
    expect(peekEl()).toBe(panel);
    dialog.remove();
    await press(paneArea);
    expect(peekEl()).toBeNull();
  });

  it('Escape closes it from the moment it opens and goes back to its tile', async () => {
    await mount(['one']);
    const panel = await openPeek('one');
    expect(document.activeElement).toBe(panel);
    const escape = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    panel.dispatchEvent(escape);
    await tick();
    expect(escape.defaultPrevented).toBe(true);
    expect(peekEl()).toBeNull();
    expect(document.activeElement).toBe(tile('one'));
  });

  it('closes when the window loses focus, and when its project goes', async () => {
    await mount(['one', 'two']);
    await openPeek('one');
    window.dispatchEvent(new Event('blur'));
    await tick();
    expect(peekEl()).toBeNull();
    await openPeek('one');
    removeProjectLocal('one');
    await tick();
    expect(peekEl()).toBeNull();
    expect(tile('one')).toBeNull();
    expect(tile('two')).not.toBeNull();
  });
});

it('the Assistants tile sits pinned outside the project scroller with its own divider and right-click menu', async () => {
  applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
  const rail = await mount(['one']);
  const assistantsTile = rail.querySelector<HTMLElement>('[data-testid="sidebar-rail-assistants"]')!;
  const scroller = rail.querySelector<HTMLElement>('[data-testid="sidebar-rail-projects"]')!;
  expect(scroller.contains(assistantsTile)).toBe(false);
  expect(rail.querySelector('[data-testid="sidebar-rail-assistants-divider"]')).not.toBeNull();
  // Right-click offers New Assistant… and Escape from the focused item returns focus to the tile.
  await fireEvent.contextMenu(assistantsTile);
  await waitFor(() => expect(document.querySelector('[role="menuitem"]')?.textContent).toContain('New Assistant'));
  await waitFor(() => expect(document.activeElement?.getAttribute('role')).toBe('menuitem'));
  (document.activeElement as HTMLElement).dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
  await tick();
  expect(document.querySelector('[role="menu"]')).toBeNull();
  expect(document.activeElement).toBe(assistantsTile);

  // Outside click closes the menu without stealing focus back to the tile.
  const outside = document.createElement('button');
  outside.textContent = 'Outside';
  paneArea.append(outside);
  await fireEvent.contextMenu(assistantsTile);
  await waitFor(() => expect(document.activeElement?.getAttribute('role')).toBe('menuitem'));
  await press(outside);
  expect(document.querySelector('[role="menu"]')).toBeNull();
  expect(document.activeElement).not.toBe(assistantsTile);

  // Sibling project rail menu: Escape also returns focus to the project tile.
  await fireEvent.contextMenu(tile('one'));
  await waitFor(() => expect(document.activeElement?.getAttribute('role')).toBe('menuitem'));
  (document.activeElement as HTMLElement).dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
  await tick();
  expect(document.querySelector('[role="menu"]')).toBeNull();
  expect(document.activeElement).toBe(tile('one'));

  await press(assistantsTile);
  const panel = peekEl()!;
  expect(getSidebarPeek()).toEqual({ kind: 'assistants' });
  expect(panel.querySelector('[data-testid="sidebar-assistants-section"]')).not.toBeNull();
  expect(panel.querySelector('[data-testid="sidebar-projects-section"]')).toBeNull();
  expect(panel.querySelector('[data-testid^="sidebar-section-toggle"]')).toBeNull();
  // Turned off, the tile, divider and peek all go away.
  applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
  await tick();
  await tick();
  expect(peekEl()).toBeNull();
  expect(rail.querySelector('[data-testid="sidebar-rail-assistants"]')).toBeNull();
  expect(rail.querySelector('[data-testid="sidebar-rail-assistants-divider"]')).toBeNull();
});

it('a tile\'s menu has no Rename, and the icon dialog it opens outlives the rail', async () => {
  await mount(['one']);
  await fireEvent.contextMenu(tile('one'));
  const items = () => [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')];
  await waitFor(() => expect(items().length).toBeGreaterThan(0));
  const labels = items().map((el) => el.textContent!.trim());
  expect(labels).toContain('New Thread');
  expect(labels).toContain('Archive Project');
  expect(labels).not.toContain('Rename Project');
  await press(items().find((el) => el.textContent!.trim() === 'Project Icon…')!);
  expect(document.querySelector('[role="dialog"]')).not.toBeNull();
  toggleSidebarCollapsed();
  await tick();
  expect(shell.querySelector('[data-testid="sidebar-rail"]')).toBeNull();
  expect(document.querySelector('[role="dialog"]')).not.toBeNull();
});

it('a tile\'s menu open as the rail goes is not open when it comes back', async () => {
  await mount(['one']);
  await fireEvent.contextMenu(tile('one'));
  await waitFor(() => expect(document.querySelector('[role="menu"]')).not.toBeNull());
  toggleSidebarCollapsed();
  await waitFor(() => expect(document.querySelector('[role="menu"]')).toBeNull());
  toggleSidebarCollapsed();
  await tick();
  expect(tile('one')).not.toBeNull();
  expect(document.querySelector('[role="menu"]')).toBeNull();
});

describe('a dialog opened in a project\'s peek', () => {
  const dialog = () => document.querySelector<HTMLElement>('[role="dialog"]');
  const button = (name: string) => [...dialog()!.querySelectorAll<HTMLElement>('button')]
    .find((el) => (el.getAttribute('aria-label') ?? el.textContent!.trim()) === name)!;

  async function openIconDialog(name: string): Promise<void> {
    const panel = await openPeek(name);
    await fireEvent.contextMenu(panel.querySelector('[data-testid="project-item-label"]')!);
    const item = await waitFor(() => {
      const found = [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find((el) => el.textContent!.trim() === 'Project Icon…');
      expect(found).toBeDefined();
      return found!;
    });
    await press(item);
    expect(dialog()).not.toBeNull();
  }

  it.each([
    ['the window widening', () => setAppShellWidth(1600)],
    ['the sidebar toggled', () => toggleSidebarCollapsed()],
    ['the search command', () => openSidebarPeek()],
  ])('keeps its draft through %s, a folded project included', async (_name, change) => {
    toggleSidebarCollapsed();
    setAppShellWidth(700);
    setEntryExpanded('two', false);
    await mount(['one', 'two']);
    await openIconDialog('two');
    await press(button('Rocket'));
    const opened = dialog();
    change();
    await tick();
    await tick();
    expect(dialog()).toBe(opened);
    expect(button('Rocket').getAttribute('aria-pressed')).toBe('true');
    await press(button('Save'));
    expect(projectIcon('two')).toMatchObject({ kind: 'symbol', symbol: 'Rocket' });
    await waitFor(() => expect(dialog()).toBeNull());
    // Then the sidebar is what the change made it.
    await waitFor(() => expect(shell.querySelector('[data-testid="sidebar-search-button"]')).not.toBeNull());
    expect(entryRecordForTest('two').expanded).toBe(false);
  });
});

describe('keys in a project\'s peek', () => {
  async function chooseFromMenu(on: Element, label: string): Promise<void> {
    await fireEvent.contextMenu(on);
    const item = await waitFor(() => {
      const found = [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find((el) => el.textContent!.trim() === label);
      expect(found).toBeDefined();
      return found!;
    });
    await press(item);
  }

  it.each([
    ['a thread', '[data-sidebar-thread-id="t-one"]', 'Rename Thread', 'Rename Thread'],
    ['a group', '[data-testid="thread-group-row"]', 'Rename Group', 'Rename Group'],
    ['the project', '[data-testid="project-item-label"]', 'Rename Project', 'Rename Project'],
  ])('Escape twice leaves the rename of %s, then the peek, for its tile', async (_name, row, item, field) => {
    setBindingMock('ListThreadGroups', async () => [{ id: 'g', projectId: 'one', name: 'Group', createdAt: 0, updatedAt: 0 }]);
    await mount(['one']);
    const panel = await openPeek('one');
    // Escapes the sidebar leaves alone, which are the thread's Interrupt.
    const loose = vi.fn();
    const onWindow = (event: KeyboardEvent) => { if (!event.defaultPrevented) loose(event.key); };
    window.addEventListener('keydown', onWindow);
    onTestFinished(() => window.removeEventListener('keydown', onWindow));
    await chooseFromMenu(await waitFor(() => {
      const el = panel.querySelector(row);
      expect(el).not.toBeNull();
      return el!;
    }), item);
    const input = await waitFor(() => {
      const el = panel.querySelector<HTMLInputElement>(`input[aria-label="${field}"]`);
      expect(document.activeElement).toBe(el);
      return el!;
    });
    await userEvent.keyboard('{Escape}');
    expect(input.isConnected).toBe(false);
    expect(peekEl()).toBe(panel);
    expect(panel.contains(document.activeElement)).toBe(true);
    await userEvent.keyboard('{Escape}');
    expect(peekEl()).toBeNull();
    expect(document.activeElement).toBe(tile('one'));
    expect(loose).not.toHaveBeenCalled();
  });

  it('the header\'s buttons and its rename field take Enter and Space', async () => {
    const created = setBindingMock('CreateThreadGroup', vi.fn(async () => { throw new Error('not here'); }));
    const renamed = setBindingMock('RenameProject', vi.fn(async (_id: string, name: string) => ({ ...project('one', 0).project, name })));
    await mount(['one']);
    const panel = await openPeek('one');
    const newGroup = panel.querySelector<HTMLElement>('[data-testid="project-item-new-group"]')!;
    newGroup.focus();
    await userEvent.keyboard('{Enter}');
    await waitFor(() => expect(created).toHaveBeenCalledTimes(1));
    newGroup.focus();
    await userEvent.keyboard(' ');
    await waitFor(() => expect(created).toHaveBeenCalledTimes(2));
    await chooseFromMenu(panel.querySelector('[data-testid="project-item-label"]')!, 'Rename Project');
    await waitFor(() => expect(document.activeElement).toBe(panel.querySelector('input[aria-label="Rename Project"]')));
    await userEvent.keyboard('Two words{Enter}');
    await waitFor(() => expect(renamed).toHaveBeenCalledWith('one', 'Two words'));
  });
});

it('a peek keeps half the height of a window made short under it', async () => {
  await mount(Array.from({ length: 16 }, (_, i) => `p${i}`));
  for (const name of ['p7', 'p15']) {
    await page.viewport(1400, 800);
    const panel = await openPeek(name);
    const tall = panel.getBoundingClientRect().height;
    await page.viewport(1400, 260);
    const box = panel.getBoundingClientRect();
    expect(box.height, name).toBeGreaterThanOrEqual(Math.min(tall, 260 / 2 - 8) - 1);
    expect(box.top, name).toBeGreaterThanOrEqual(0);
    expect(box.bottom, name).toBeLessThanOrEqual(260);
  }
});

describe('moving between the sidebar and the rail', () => {
  it('settles the panes in one step and slides only what comes in', async () => {
    await mount(['one']);
    expect(paneArea.getBoundingClientRect().left).toBe(48);
    toggleSidebarCollapsed();
    await tick();
    // Mid-entrance, the panes are already where they end up.
    const docked = shell.querySelector<HTMLElement>('[data-testid="sidebar"]')!;
    expect(paneArea.getBoundingClientRect().left).toBe(300);
    expect(Number(getComputedStyle(docked).opacity)).toBeLessThan(1);
    await waitFor(() => expect(getComputedStyle(docked).transform).toBe('none'));
    expect(getComputedStyle(docked).opacity).toBe('1');
  });

  it('does not animate in low power mode', async () => {
    applySettingsSnapshot(makeSettings({ lowPowerMode: true }));
    await mount(['one']);
    toggleSidebarCollapsed();
    await tick();
    const docked = shell.querySelector<HTMLElement>('[data-testid="sidebar"]')!;
    expect(getComputedStyle(docked).opacity).toBe('1');
    expect(getComputedStyle(docked).transform).toBe('none');
  });
});

it('anchors Mac peeks to the rail below the titlebar and keeps both in native airspace', async () => {
  vi.stubGlobal('__aoMacWindowChrome', { fullscreen: false });
  onTestFinished(installMacWindowChrome());
  const rail = await mount(['one']);
  const panel = await openPeek('one');
  const box = panel.getBoundingClientRect();
  expect(rail.getBoundingClientRect().top).toBe(52);
  expect(box.left).toBe(56);
  const tileRect = tile('one').getBoundingClientRect();
  const headerRect = panel.querySelector<HTMLElement>('[data-sidebar-motion-anchor]')!.getBoundingClientRect();
  expect(Math.abs((headerRect.top + headerRect.height / 2) - (tileRect.top + tileRect.height / 2))).toBeLessThanOrEqual(2);
  const hairline = shell.querySelector<HTMLElement>('[data-testid="mac-corner-hairline"]')!.getBoundingClientRect();
  expect(hairline.left).toBe(48);
  expect(hairline.right).toBe(120);
  expect(airspaceIntersects({ left: 80, right: 130, top: 0, bottom: 52 })).toBe(false);
  expect(airspaceIntersects({ left: 80, right: 130, top: box.top + 2, bottom: box.bottom })).toBe(true);
  await press(rail.querySelector<HTMLElement>('[data-testid="sidebar-rail-search"]')!);
  const full = peekEl()!;
  await waitFor(() => expect(getComputedStyle(full).opacity).toBe('1'));
  expect(full.getBoundingClientRect().left).toBe(0);
  expect(full.querySelector('.sidebar-toolbar')!.getBoundingClientRect().height).toBe(52);
  expect(airspaceIntersects({ left: 80, right: 130, top: 0, bottom: 52 })).toBe(true);
  expect(airspaceSurfaces()).toHaveLength(0);
});

it('keeps waiting badge, activity dot, and tile marks inside the rail across 8px, 16px, and 32px root scales', async () => {
  const prevRootFontSize = document.documentElement.style.fontSize;
  onTestFinished(() => { document.documentElement.style.fontSize = prevRootFontSize; });

  applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
  setBindingMock('ListProjects', async () => [project('one', 0)]);
  setBindingMock('ListThreads', async () => [thread('t-wait', 'one'), thread('t-run', 'one')]);
  await loadSidebarCatalogs();
  listCatalogTreesForTest();
  setThreadStatus('t-wait', 'pending-approval');
  projectTurnStarted('t-run', 'turn', 0, 0);
  render(Sidebar, { target: shell, props: { pane: null, onOpenSettings: () => {} } });
  shell.append(paneArea);
  await tick();

  const checkScales = async (label: string, mac: boolean) => {
    const rail = shell.querySelector<HTMLElement>('[data-testid="sidebar-rail"]')!;
    const assistantsTile = rail.querySelector<HTMLElement>('[data-testid="sidebar-rail-assistants"]')!;
    for (const rootPx of [8, 16, 32]) {
      document.documentElement.style.fontSize = `${rootPx}px`;
      await tick();
      const railRect = rail.getBoundingClientRect();
      const projectBtn = tile('one');
      const badgeEl = projectBtn.querySelector<HTMLElement>('[data-testid="sidebar-rail-need-you"]')!;
      const dotEl = projectBtn.querySelector<HTMLElement>('[data-testid="sidebar-rail-status-dot"]')!;
      const innerMark = (dotEl.firstElementChild as HTMLElement).getBoundingClientRect();
      const badge = badgeEl.getBoundingClientRect();
      const dot = dotEl.getBoundingClientRect();
      expect(badge.left, `${label} ${rootPx}px badge left`).toBeGreaterThanOrEqual(railRect.left - 0.5);
      expect(badge.right, `${label} ${rootPx}px badge right`).toBeLessThanOrEqual(railRect.right + 0.5);
      expect(dot.left, `${label} ${rootPx}px dot left`).toBeGreaterThanOrEqual(railRect.left - 0.5);
      expect(dot.right, `${label} ${rootPx}px dot right`).toBeLessThanOrEqual(railRect.right + 0.5);
      expect(badge.bottom, `${label} ${rootPx}px non-intersecting`).toBeLessThan(dot.top);
      if (mac && rootPx === 32) {
        // Clamped outer dot + clamped padding keeps the inner mark full 6px (so hollow interrupted stays legible).
        expect(innerMark.width, 'mac 32px inner dot width').toBeGreaterThanOrEqual(5.5);
        expect(innerMark.height, 'mac 32px inner dot height').toBeGreaterThanOrEqual(5.5);
        expect(Number.parseFloat(getComputedStyle(badgeEl).paddingLeft), 'mac 32px badge padding').toBeLessThanOrEqual(4.5);
        // Project monogram and Assistants tile marks must clamp to the 38px button instead of overflowing at 64px.
        for (const [name, btn] of [['project', projectBtn], ['assistants', assistantsTile]] as const) {
          const btnRect = btn.getBoundingClientRect();
          const markRect = btn.querySelector<Element>('.rail-tile-mark > *')!.getBoundingClientRect();
          expect(btnRect.width, `mac 32px ${name} button width`).toBeLessThanOrEqual(38.5);
          expect(btnRect.height, `mac 32px ${name} button height`).toBeLessThanOrEqual(38.5);
          expect(markRect.width, `mac 32px ${name} mark width`).toBeLessThanOrEqual(btnRect.width + 0.5);
          expect(markRect.height, `mac 32px ${name} mark height`).toBeLessThanOrEqual(btnRect.height + 0.5);
          expect(markRect.left, `mac 32px ${name} mark left`).toBeGreaterThanOrEqual(btnRect.left - 0.5);
          expect(markRect.right, `mac 32px ${name} mark right`).toBeLessThanOrEqual(btnRect.right + 0.5);
          expect(markRect.top, `mac 32px ${name} mark top`).toBeGreaterThanOrEqual(btnRect.top - 0.5);
          expect(markRect.bottom, `mac 32px ${name} mark bottom`).toBeLessThanOrEqual(btnRect.bottom + 0.5);
        }
      }
    }
  };

  await checkScales('non-mac', false);
  vi.stubGlobal('__aoMacWindowChrome', { fullscreen: false });
  onTestFinished(installMacWindowChrome());
  await tick();
  await checkScales('mac', true);
});

describe('rail keyboard navigation', () => {
  it('stepSidebarRailTile opens the active tile first, wraps across Assistants and projects, and Escape restores pre-step focus', async () => {
    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
    setBindingMock('SwitchThread', async () => null);
    const pane = createThreadPane();
    setBindingMock('ListProjects', async () => [project('one', 0), project('two', 1)]);
    const tTwo = thread('t-two', 'two');
    setBindingMock('ListThreads', async () => [thread('t-one', 'one'), tTwo]);
    await loadSidebarCatalogs();
    listCatalogTreesForTest();
    pane.replaceThread(tTwo);

    render(Sidebar, { target: shell, props: { pane, onOpenSettings: () => {} } });
    const composer = document.createElement('textarea');
    paneArea.append(composer);
    shell.append(paneArea);
    await tick();

    composer.focus();
    expect(document.activeElement).toBe(composer);

    // First step from rail with no peek opens the active tile ('two').
    stepSidebarRailTile(1);
    await waitFor(() => {
      expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'two' });
      expect(document.activeElement).toBe(peekEl());
    });
    // Tile-stepping leaves cursor unscoped/inert.
    expect(isSidebarCursorShown()).toBe(false);

    // Next step wraps to Assistants (first tile), then 'one'.
    stepSidebarRailTile(1);
    await waitFor(() => expect(getSidebarPeek()).toEqual({ kind: 'assistants' }));
    stepSidebarRailTile(1);
    await waitFor(() => expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'one' }));
    // Stepping back returns to Assistants.
    stepSidebarRailTile(-1);
    await waitFor(() => expect(getSidebarPeek()).toEqual({ kind: 'assistants' }));

    // Escape closes the peek and restores focus to the composer captured before the first step.
    await userEvent.keyboard('{Escape}');
    expect(peekEl()).toBeNull();
    expect(document.activeElement).toBe(composer);
  });

  it('stepSidebarRailTile is inert when docked, in full peek, or while a rail menu is open', async () => {
    await mount(['one', 'two']);
    // Full peek open: stepTile does not switch to a scoped peek.
    openSidebarPeek();
    await tick();
    stepSidebarRailTile(1);
    await tick();
    expect(getSidebarPeek()).toEqual({ kind: 'all' });
    closeSidebarPeek();
    await tick();

    // Rail context menu open: stepTile does not open a peek under it.
    await fireEvent.contextMenu(tile('one'));
    await waitFor(() => expect(document.querySelector('[role="menu"]')).not.toBeNull());
    stepSidebarRailTile(1);
    await tick();
    expect(getSidebarPeek()).toBeNull();
    (document.activeElement as HTMLElement).dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    await tick();

    // Docked: stepTile is a no-op.
    toggleSidebarCollapsed();
    await tick();
    stepSidebarRailTile(1);
    await tick();
    expect(sidebarPresentation()).toBe('docked');
    expect(getSidebarPeek()).toBeNull();
  });

  it('stepSidebarRailCursor steps inside peeks without docking, skips empty tiles, crosses tile edges, and drives arrows and Enter', async () => {
    setBindingMock('SwitchThread', async () => null);
    const pane = createThreadPane();
    const tA1 = { ...thread('t-a1', 'a'), updatedAt: 200 };
    const tA2 = { ...thread('t-a2', 'a'), updatedAt: 100 };
    const tC1 = { ...thread('t-c1', 'c'), updatedAt: 150 };
    setBindingMock('ListProjects', async () => [project('a', 0), project('empty', 1), project('c', 2)]);
    setBindingMock('ListThreads', async () => [tA1, tA2, tC1]);
    await loadSidebarCatalogs();
    listCatalogTreesForTest();
    pane.replaceThread(tA1);

    render(Sidebar, { target: shell, props: { pane, onOpenSettings: () => {} } });
    const composer = document.createElement('textarea');
    paneArea.append(composer);
    shell.append(paneArea);
    await tick();
    composer.focus();

    // Mod+J from rail opens 'a' without docking and lands on active thread t-a1 without stepping.
    stepSidebarRailCursor(1, tA1.id);
    await waitFor(() => {
      expect(getSidebarCursorThreadId()).toBe('t-a1');
      expect(document.activeElement).toBe(peekEl());
    });
    expect(sidebarPresentation()).toBe('peek');
    expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'a' });
    expect(isSidebarCursorShown()).toBe(true);

    // ArrowDown steps to t-a2; another ArrowDown crosses 'empty' and lands on c's first row t-c1.
    await userEvent.keyboard('{ArrowDown}');
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-a2'));
    await userEvent.keyboard('{ArrowDown}');
    await waitFor(() => expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'c' }));
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-c1'));
    expect(isSidebarCursorShown()).toBe(true);

    // ArrowUp from c's first row crosses back over 'empty' to a's last row t-a2.
    await userEvent.keyboard('{ArrowUp}');
    await waitFor(() => expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'a' }));
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-a2'));

    // Opening a context menu inside the cursor-scoped peek drops scoped cursor visibility.
    await fireEvent.contextMenu(peekEl()!.querySelector('[data-sidebar-thread-id="t-a2"]')!);
    await waitFor(() => expect(document.querySelector('[role="menu"]')).not.toBeNull());
    expect(isSidebarCursorShown()).toBe(false);
    (document.activeElement as HTMLElement).dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    await tick();

    // Re-seed from a focused thread row via ArrowDown: moves focus to peekEl and advances.
    const rowA1 = peekEl()!.querySelector<HTMLElement>('[data-sidebar-thread-id="t-a1"]')!;
    rowA1.focus();
    await userEvent.keyboard('{ArrowDown}');
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-a2'));
    expect(document.activeElement).toBe(peekEl());

    // Printable keys and modified Enter are NOT swallowed by onBodyKeydown.
    const letter = new KeyboardEvent('keydown', { key: 'a', bubbles: true, cancelable: true });
    peekEl()!.dispatchEvent(letter);
    expect(letter.defaultPrevented).toBe(false);
    const altEnter = new KeyboardEvent('keydown', { key: 'Enter', altKey: true, shiftKey: true, bubbles: true, cancelable: true });
    peekEl()!.dispatchEvent(altEnter);
    expect(altEnter.defaultPrevented).toBe(false);

    // Plain Enter on peekEl activates t-a2 and closes the peek.
    await userEvent.keyboard('{Enter}');
    await waitFor(() => expect(peekEl()).toBeNull());
    expect(getSidebarCursorThreadId()).toBeNull();
  });

  it('refuses activating a cursor row hidden by a project fold, collapsed group, or search filter, and steps over folded-only projects', async () => {
    setBindingMock('SwitchThread', async () => null);
    setBindingMock('ListThreadGroups', async () => [
      { id: 'g-folded', projectId: 'folded-only', name: 'Folded Group', createdAt: 0, updatedAt: 100 },
      { id: 'g-a', projectId: 'a', name: 'A Group', createdAt: 0, updatedAt: 100 },
    ]);
    const pane = createThreadPane();
    const tA1 = { ...thread('t-a1', 'a'), title: 'Alpha primary', updatedAt: 300 };
    const tAGrouped = { ...thread('t-a-grp', 'a'), title: 'Alpha grouped', groupId: 'g-a', updatedAt: 200 };
    const tFoldedOnly = { ...thread('t-fo', 'folded-only'), title: 'Hidden inside group', groupId: 'g-folded', updatedAt: 250 };
    const tC1 = { ...thread('t-c1', 'c'), title: 'Charlie solo', updatedAt: 150 };
    setBindingMock('ListProjects', async () => [project('a', 0), project('folded-only', 1), project('c', 2)]);
    setBindingMock('ListThreads', async () => [tA1, tAGrouped, tFoldedOnly, tC1]);
    await loadSidebarCatalogs();
    listCatalogTreesForTest();
    setEntryExpanded('c', false);
    if (isGroupExpanded('g-folded')) toggleGroup('g-folded');
    if (!isGroupExpanded('g-a')) toggleGroup('g-a');
    pane.replaceThread(tA1);

    render(Sidebar, { target: shell, props: { pane, onOpenSettings: () => {} } });
    shell.append(paneArea);
    await tick();

    // Start on a's peek: group g-a (t-a-grp) sorts above ungrouped t-a1.
    // Mod+J lands on active t-a1 (row 1); ArrowUp moves to non-active t-a-grp (row 0).
    stepSidebarRailCursor(1, tA1.id);
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-a1'));
    await userEvent.keyboard('{ArrowUp}');
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-a-grp'));
    expect(isSidebarCursorActivatable(peekEl())).toBe(true);

    // Collapsing g-a hides non-active t-a-grp inside the same scoped peek: cursor is no longer activatable.
    toggleGroup('g-a');
    await tick();
    expect(isSidebarCursorActivatable(peekEl())).toBe(false);
    await userEvent.keyboard('{Enter}');
    await tick();
    expect(peekEl()).not.toBeNull();

    // Re-expand g-a, step down to t-a1, then step down across folded-only (0 rendered rows) in ONE step straight to c.
    toggleGroup('g-a');
    await tick();
    await userEvent.keyboard('{ArrowDown}');
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-a1'));
    await userEvent.keyboard('{ArrowDown}');
    await waitFor(() => expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'c' }));
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-c1'));

    // Stepping backward from c skips folded-only in ONE step back to a's last row (t-a1).
    await userEvent.keyboard('{ArrowUp}');
    await waitFor(() => expect(getSidebarPeek()).toEqual({ kind: 'project', rowKey: 'a' }));
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-a1'));

    // Step back to c, then dock while c is folded: c's row is not rendered so cursor is NOT activatable.
    await userEvent.keyboard('{ArrowDown}');
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-c1'));
    toggleSidebarCollapsed();
    await tick();
    expect(sidebarPresentation()).toBe('docked');
    expect(isSidebarCursorActivatable()).toBe(false);
    // Expanding c restores visibility and activatability of the preserved cursor.
    setEntryExpanded('c', true);
    await tick();
    expect(isSidebarCursorActivatable()).toBe(true);
  });

  it('steps filtered rows in both directions while full-peek search input is focused, and blocks behind a real Project Icon modal', async () => {
    setBindingMock('SwitchThread', async () => null);
    const t1 = { ...thread('t-match-1', 'one'), title: 'Rocket one', updatedAt: 300 };
    const t2 = { ...thread('t-match-2', 'one'), title: 'Rocket two', updatedAt: 200 };
    const t3 = { ...thread('t-other', 'one'), title: 'Unrelated', updatedAt: 100 };
    setBindingMock('ListProjects', async () => [project('one', 0)]);
    setBindingMock('ListThreads', async () => [t1, t2, t3]);
    await loadSidebarCatalogs();
    listCatalogTreesForTest();

    const rail = await mount(['one']);
    // Re-seed with our 3 threads so search can filter them.
    setBindingMock('ListThreads', async () => [t1, t2, t3]);
    await loadSidebarCatalogs();
    listCatalogTreesForTest();
    await tick();

    // Open full peek via rail Search (focuses <input type="search">).
    await press(rail.querySelector<HTMLElement>('[data-testid="sidebar-rail-search"]')!);
    const searchInput = await waitFor(() => {
      const el = peekEl()?.querySelector<HTMLInputElement>('input[type="search"]');
      expect(el).not.toBeNull();
      return el!;
    });
    await waitFor(() => expect(document.activeElement).toBe(searchInput));
    setThreadFilterQuery('rocket');
    await tick();

    // Mod+J / Mod+K step through the 2 filtered rows while the search input keeps focus.
    stepSidebarRailCursor(1, null);
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-match-1'));
    expect(document.activeElement).toBe(searchInput);
    expect(isSidebarCursorActivatable()).toBe(true);
    stepSidebarRailCursor(1, null);
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-match-2'));
    stepSidebarRailCursor(-1, null);
    await waitFor(() => expect(getSidebarCursorThreadId()).toBe('t-match-1'));

    // Refining the filter hides t-match-1: cursor is no longer activatable.
    setThreadFilterQuery('two');
    await tick();
    expect(isSidebarCursorActivatable()).toBe(false);
    setThreadFilterQuery('');
    closeSidebarPeek();
    await tick();

    // Open real Project Icon modal from the rail tile: it registers as an overlay
    // surface so the overlay-gated commands stay blocked behind it.
    await fireEvent.contextMenu(tile('one'));
    const iconItem = await waitFor(() => {
      const found = [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find((el) => el.textContent?.includes('Project Icon'));
      expect(found).toBeDefined();
      return found!;
    });
    await press(iconItem);
    const dialog = await waitFor(() => {
      const el = document.querySelector<HTMLElement>('[role="dialog"]');
      expect(el).not.toBeNull();
      return el!;
    });
    expect(airspaceSurfaces().length).toBeGreaterThan(0);
    expect(peekEl()).toBeNull();
    expect(dialog.isConnected).toBe(true);
  });

  it('stepSidebarRailCursor leaves no blank peek open when every project is folded-only', async () => {
    setBindingMock('ListThreadGroups', async () => [
      { id: 'g-only', projectId: 'one', name: 'Collapsed', createdAt: 0, updatedAt: 100 },
    ]);
    const tOnly = { ...thread('t-only', 'one'), groupId: 'g-only', updatedAt: 100 };
    setBindingMock('ListProjects', async () => [project('one', 0)]);
    setBindingMock('ListThreads', async () => [tOnly]);
    await loadSidebarCatalogs();
    listCatalogTreesForTest();
    if (isGroupExpanded('g-only')) toggleGroup('g-only');

    render(Sidebar, { target: shell, props: { pane: null, onOpenSettings: () => {} } });
    const composer = document.createElement('textarea');
    paneArea.append(composer);
    shell.append(paneArea);
    await tick();
    composer.focus();

    stepSidebarRailCursor(1, null);
    await waitFor(() => expect(peekEl()).toBeNull());
    expect(isSidebarCursorShown()).toBe(false);
    expect(document.activeElement).toBe(composer);
  });

  it('jumpSidebarRailTile opens, switches, toggles, promotes hover peeks, and handles Assistants + out-of-range indices', async () => {
    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
    const aOne = { ...thread('t-a', 'one'), updatedAt: 100 };
    const bOne = { ...thread('t-b', 'two'), updatedAt: 200 };
    const asst = { ...thread('t-asst', ''), threadKind: 'assistant', updatedAt: 300 } as Thread;
    setBindingMock('ListProjects', async () => [project('one', 0), project('two', 1)]);
    setBindingMock('ListThreads', async () => [aOne, bOne, asst]);
    await loadSidebarCatalogs();
    listCatalogTreesForTest();

    render(Sidebar, { target: shell, props: { pane: null, onOpenSettings: () => {} } });
    const composer = document.createElement('textarea');
    paneArea.append(composer);
    shell.append(paneArea);
    await tick();
    composer.focus();

    // Index 1 opens the first project peek and focuses it.
    jumpSidebarRailTile(1);
    await waitFor(() => {
      expect(peekEl()?.querySelector('[data-sidebar-thread-id="t-a"]')).not.toBeNull();
      expect(document.activeElement).toBe(peekEl());
    });

    // Index 2 switches directly to the second project while preserving returnFocus.
    jumpSidebarRailTile(2);
    await waitFor(() => {
      expect(peekEl()?.querySelector('[data-sidebar-thread-id="t-b"]')).not.toBeNull();
      expect(document.activeElement).toBe(peekEl());
    });

    // Index 0 jumps straight to Assistants.
    jumpSidebarRailTile(0);
    await waitFor(() => {
      expect(getSidebarPeek()).toEqual({ kind: 'assistants' });
      expect(peekEl()?.querySelector('[data-testid="sidebar-assistants-section"]')).not.toBeNull();
      expect(document.activeElement).toBe(peekEl());
    });

    // Repeating index 0 toggles the pinned peek closed and restores composer focus.
    jumpSidebarRailTile(0);
    await waitFor(() => expect(peekEl()).toBeNull());
    expect(document.activeElement).toBe(composer);

    // Hovering project 1 then jumping to 1 promotes and focuses it instead of closing.
    const firstTile = tile('one');
    firstTile.dispatchEvent(new PointerEvent('pointerenter', { bubbles: true, pointerType: 'mouse', buttons: 0 }));
    await waitFor(() => expect(peekEl()?.querySelector('[data-sidebar-thread-id="t-a"]')).not.toBeNull());
    expect(document.activeElement).toBe(composer);
    jumpSidebarRailTile(1);
    await waitFor(() => {
      expect(peekEl()?.querySelector('[data-sidebar-thread-id="t-a"]')).not.toBeNull();
      expect(document.activeElement).toBe(peekEl());
    });

    // Out-of-range index leaves the open peek untouched.
    jumpSidebarRailTile(9);
    await tick();
    expect(peekEl()?.querySelector('[data-sidebar-thread-id="t-a"]')).not.toBeNull();
    jumpSidebarRailTile(1);
    await waitFor(() => expect(peekEl()).toBeNull());
    expect(document.activeElement).toBe(composer);

    // When Assistants are off, index 0 is a clean no-op.
    applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
    await tick();
    jumpSidebarRailTile(0);
    await tick();
    expect(peekEl()).toBeNull();
  });

  it('shows 0..9 jump hints on deliberate Alt/Option hold, respects unbound slots and overlays, and clamps on Mac max zoom', async () => {
    onTestFinished(() => {
      resetKeybindingsStore();
      document.documentElement.style.fontSize = '';
      window.dispatchEvent(new KeyboardEvent('keyup', { key: 'Alt', bubbles: true }));
    });
    vi.stubGlobal('__aoMacWindowChrome', { fullscreen: false });
    onTestFinished(installMacWindowChrome());
    document.documentElement.style.fontSize = '32px';

    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
    setBindingMock('ListProjects', async () => [project('one', 0), project('two', 1)]);
    setBindingMock('ListThreads', async () => [thread('t-a', 'one'), thread('t-b', 'two')]);
    await loadSidebarCatalogs();
    listCatalogTreesForTest();

    setKeybindingsForTest([
      { key: 'alt+0', command: 'sidebar.rail.jump.0' },
      { key: '', command: 'sidebar.rail.jump.1', defaultId: 'sidebar.rail.jump.1', defaultKey: 'alt+1' },
      { key: 'alt+2', command: 'sidebar.rail.jump.2' },
    ]);

    render(Sidebar, { target: shell, props: { pane: null, onOpenSettings: () => {} } });
    await tick();
    const railEl = shell.querySelector<HTMLElement>('[data-testid="sidebar-rail"]')!;

    // Hold Alt past the 220ms deliberate-hold delay.
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Alt', altKey: true, bubbles: true }));
    await waitFor(() => {
      const hints = Array.from(railEl.querySelectorAll<HTMLElement>('[data-testid="sidebar-rail-jump-hint"]'))
        .map((el) => el.textContent?.trim());
      expect(hints).toEqual(['0', '2']);
    });

    // At 32px root on Mac, the badge stays clamped inside the 48px rail.
    const railRect = railEl.getBoundingClientRect();
    for (const hint of railEl.querySelectorAll<HTMLElement>('[data-testid="sidebar-rail-jump-hint"]')) {
      const box = hint.getBoundingClientRect();
      expect(box.left).toBeGreaterThanOrEqual(railRect.left);
      expect(box.width).toBeLessThanOrEqual(24);
      expect(box.height).toBeLessThanOrEqual(20);
    }

    // An open airspace overlay hides the hints immediately.
    const overlay = document.createElement('div');
    document.body.append(overlay);
    const releaseOverlay = registerAirspaceSurface(overlay);
    await waitFor(() => expect(railEl.querySelectorAll('[data-testid="sidebar-rail-jump-hint"]')).toHaveLength(0));
    releaseOverlay();
    overlay.remove();
    await waitFor(() => expect(railEl.querySelectorAll('[data-testid="sidebar-rail-jump-hint"]')).toHaveLength(2));

    // Releasing Alt hides the hints.
    window.dispatchEvent(new KeyboardEvent('keyup', { key: 'Alt', bubbles: true }));
    await waitFor(() => expect(railEl.querySelectorAll('[data-testid="sidebar-rail-jump-hint"]')).toHaveLength(0));
  });
});
