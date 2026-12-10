// Integration tests covering the command palette + keybindings + sidebar
// thread navigation working together through the full App mount.

import { describe, expect, it, beforeAll, beforeEach, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import App from '../../App.svelte';
import type { Project, Thread, ThreadGroup } from '../../lib/types/models';
import { setBindingMock } from '../mocks/bindings-app';
import {
  flush,
  installAnimateShim,
  installAppDefaults,
  installComposerDefaults,
  installThreadViewDefaults,
  makeIntegrationThread,
  resetAppState,
  seedSidebarProject,
} from './_helpers';
import { setPaneLayoutItemsForTest } from '../../lib/stores/paneLayout.svelte';
import { answerBackPress } from '../../lib/native/lifecycle';
import { offeredCommands, registerCommand } from '../../lib/stores/commandRegistry.svelte';
import { getCompactScreen, noteCompactPaneShown, setCompactLayoutForTest, showCompactList, showCompactThread } from '../../lib/stores/layoutMode.svelte';
import { setThreadFilterQuery } from '../../lib/stores/threadFilter.svelte';
import { isSidebarCollapsed, setSidebarCollapsed } from '../../lib/stores/sidebarLayout.svelte';
import { getSidebarJumpThreadIds } from '../../lib/stores/sidebarThreadOrder';
import { sidebarJumpThreadIds } from '../../lib/components/sidebar/sidebarListing';
import { setEntryExpanded } from '../../lib/stores/sidebarEntryContinuity.svelte';
import { getJumpMode } from '../../lib/stores/keyboardModifiers.svelte';
import { deleteThreadGroupLocal } from '../../lib/stores/threadGroups.svelte';
import { makeCommandContext } from '../../lib/stores/builtinCommands.svelte';

beforeAll(installAnimateShim);

async function loadKeybindingsFromMock(rules: Array<{
  key: string;
  command: string;
  when?: string;
  defaultId?: string;
  defaultKey?: string;
}>) {
  setBindingMock('GetKeybindings', async () => ({ bindings: rules }));
  const mod = await import('../../lib/stores/keybindings.svelte');
  await mod.loadKeybindings();
}

async function mountBareApp(threads: Thread[] = [], projects?: Project[], groups: ThreadGroup[] = []) {
  installAppDefaults();
  setBindingMock('ListThreads', async () => threads);
  setBindingMock('ListThreadGroups', async () => groups);
  // The sidebar is projects-first — each thread must live under a
  // project and its project must be expanded for the row to render.
  if (projects) {
    setBindingMock('ListProjects', async () => projects.map((project, index) => ({
      project,
      threadCount: threads.filter((thread) => thread.projectId === project.id).length,
      lastActive: projects.length - index,
    })));
    for (const project of projects) setEntryExpanded(project.id, true);
  } else if (threads.length > 0) seedSidebarProject(threads);
  // If any thread ends up active during the test, these are used.
  installThreadViewDefaults();
  for (const t of threads) installComposerDefaults(t.id);
  const rendered = render(App);
  await flush();
  return rendered;
}

async function waitForThreadStore(count: number): Promise<void> {
  const threadsMod = await import('../../lib/stores/threads.svelte');
  await waitFor(() => expect(threadsMod.getThreads()).toHaveLength(count));
}

describe('App integration — keybindings + palette', () => {
  beforeEach(() => {
    resetAppState();
  });

  it('Android Back navigates from a focused composer without executing its Escape shortcut', async () => {
    const thread = makeIntegrationThread({ title: 'Keep this turn running' });
    const rendered = await mountBareApp([thread]);
    await fireEvent.click(rendered.getAllByText(thread.title)[0]);
    await flush(15);
    const interrupt = vi.fn();
    registerCommand({ id: 'thread.interrupt', label: 'Interrupt', editableReachable: true, run: interrupt });
    await loadKeybindingsFromMock([{ key: 'escape', command: 'thread.interrupt' }]);
    setCompactLayoutForTest(true);
    showCompactThread();
    try {
      rendered.getByLabelText('Message Input').focus();
      expect(answerBackPress()).toBe(true);
      expect(interrupt).not.toHaveBeenCalled();
      expect(getCompactScreen()).toBe('list');
      // Physical Escape keeps its configured keyboard meaning.
      await fireEvent.keyDown(window, { key: 'Escape' });
      expect(interrupt).toHaveBeenCalledOnce();
    } finally {
      noteCompactPaneShown(null);
      setCompactLayoutForTest(false);
    }
  });

  it('Cmd+K opens the palette and focuses the list (mod+/ toggles to the input)', async () => {
    await loadKeybindingsFromMock([{ key: 'mod+k', command: 'palette.open' }]);
    const rendered = await mountBareApp();
    // Reload keybindings AFTER mount so the mount-triggered loadKeybindings
    // call doesn't wipe our rules.
    await loadKeybindingsFromMock([{ key: 'mod+k', command: 'palette.open' }]);

    await fireEvent.keyDown(window, { key: 'k', metaKey: true });
    await fireEvent.keyDown(window, { key: 'k', ctrlKey: true });
    await flush();

    const input = await waitFor(() => rendered.getByTestId('command-palette-input'));
    expect(input).toBeInTheDocument();
    // Default focus is the list root (so plain j/k navigates without
    // typing into the search box); mod+/ swings focus to the input.
    const list = document.querySelector<HTMLElement>('#palette-listbox');
    expect(list).not.toBeNull();
    await waitFor(() => expect(document.activeElement).toBe(list));
  });

  it('filters commands as the user types', async () => {
    // Seed a thread so commands gated on `hasActiveThread` (archive,
    // rename, etc) are eligible for the filter to surface.
    const thread = makeIntegrationThread({ title: 'To Filter' });
    const rendered = await mountBareApp([thread]);
    const rows = rendered.getAllByText(thread.title);
    await fireEvent.click(rows[0]);
    await flush(15);

    const { openPalette } = await import('../../lib/stores/palette.svelte');
    openPalette();
    await flush();

    const input = rendered.getByTestId('command-palette-input') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'archive' } });
    await flush();
    // Every visible option should match "archive" fuzzy.
    const options = rendered.getAllByRole('option');
    expect(options.length).toBeGreaterThan(0);
    for (const opt of options) {
      const txt = opt.textContent?.replace(/\s+/g, ' ').trim() ?? '';
      expect(txt.toLowerCase()).toContain('archive');
    }
  });

  it('Enter executes the highlighted command', async () => {
    const thread = makeIntegrationThread({ title: 'To Be Archived' });
    const archiveMock = setBindingMock('ArchiveThread', async () => ({}));
    setBindingMock('StopSession', async () => {});
    const rendered = await mountBareApp([thread]);
    // Activate the thread so `hasActiveThread` when-gate lets thread.archive
    // surface.
    const rows = rendered.getAllByText(thread.title);
    await fireEvent.click(rows[0]);
    await flush(15);

    const { openPalette } = await import('../../lib/stores/palette.svelte');
    openPalette();
    await flush();
    const input = rendered.getByTestId('command-palette-input') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'thread archive' } });
    await flush();
    await fireEvent.keyDown(input, { key: 'Enter' });
    await flush(10);

    expect(archiveMock).not.toHaveBeenCalled();
    await waitFor(() => expect(rendered.getByRole('dialog', { name: 'Archive Thread' })).toBeInTheDocument());
    await fireEvent.click(rendered.getByRole('button', { name: 'Archive' }));
    await flush(10);

    await waitFor(() => expect(archiveMock).toHaveBeenCalled());
  });

  it('palette thread delete requires confirmation before deleting', async () => {
    const thread = makeIntegrationThread({ title: 'To Be Deleted' });
    setBindingMock('GetDeleteDependents', async () => ({ pastThreads: 0, helpers: 0, workers: 0 }));
    const deleteMock = setBindingMock('DeleteThreads', async () => ({}));
    setBindingMock('StopSession', async () => {});
    const rendered = await mountBareApp([thread]);
    const rows = rendered.getAllByText(thread.title);
    await fireEvent.click(rows[0]);
    await flush(15);

    const { openPalette } = await import('../../lib/stores/palette.svelte');
    openPalette();
    await flush();
    const input = rendered.getByTestId('command-palette-input') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'thread delete' } });
    await flush();
    await fireEvent.keyDown(input, { key: 'Enter' });
    await flush(10);

    expect(deleteMock).not.toHaveBeenCalled();
    await waitFor(() => expect(rendered.getByRole('dialog', { name: 'Delete Thread' })).toBeInTheDocument());
    await fireEvent.click(rendered.getByRole('button', { name: 'Delete' }));
    await flush(10);

    await waitFor(() => expect(deleteMock).toHaveBeenCalled());
  });

  it('Escape closes the palette and returns to the app shell', async () => {
    const rendered = await mountBareApp();
    const { openPalette } = await import('../../lib/stores/palette.svelte');
    openPalette();
    await flush();
    const input = rendered.getByTestId('command-palette-input') as HTMLInputElement;
    await fireEvent.keyDown(input, { key: 'Escape' });
    await flush();
    expect(rendered.queryByTestId('command-palette-backdrop')).toBeNull();
  });

  it('numbers front-burner pins across projects and respects collapse and search', async () => {
    const projects: Project[] = ['proj-int', 'proj-next'].map((id, index) => ({
      id, name: id, path: `/tmp/project-${index}`, sortPosition: index,
      createdAt: 0, updatedAt: 0, archived: false,
    }));
    const threads: Thread[] = [
      makeIntegrationThread({ id: 't-1', title: 'Thread One', pinnedAt: 1, updatedAt: 100 }),
      makeIntegrationThread({ id: 't-2', title: 'Thread Two', pinnedAt: 1, updatedAt: 90 }),
      makeIntegrationThread({ id: 't-3', title: 'Thread Three', pinnedAt: 1, updatedAt: 80 }),
      makeIntegrationThread({ id: 'back', title: 'Back Burner', pinnedAt: 1, pinGroup: 1 }),
      makeIntegrationThread({ id: 'unpinned', title: 'Unpinned' }),
      makeIntegrationThread({ id: 't-4', title: 'Thread Four', pinnedAt: 1, projectId: 'proj-next', updatedAt: 70 }),
      makeIntegrationThread({ id: 't-5', title: 'Thread Five', pinnedAt: 1, projectId: 'proj-next', updatedAt: 60 }),
    ];
    await mountBareApp(threads, projects);
    await waitForThreadStore(threads.length);
    await loadKeybindingsFromMock([
      { key: 'mod+1', command: 'thread.jump.1' },
      { key: 'mod+4', command: 'thread.jump.4' },
      { key: 'mod+9', command: 'thread.jump.9' },
    ]);
    await waitFor(() => expect(getSidebarJumpThreadIds()).toEqual(['t-1', 't-2', 't-3', 't-4', 't-5']));

    async function jump(key: string) {
      await fireEvent.keyDown(window, { key, metaKey: true });
      await fireEvent.keyDown(window, { key, ctrlKey: true });
      await flush(15);
    }

    const paneMod = await import('../../lib/stores/panes.svelte');
    const pane = paneMod.ensureMainPane();
    // A jump from the collapsed sidebar opens the thread and keeps the rail.
    setSidebarCollapsed(true);
    await flush();
    await jump('4');
    await waitFor(() => expect(pane.thread?.id).toBe('t-4'));
    await jump('9');
    expect(pane.thread?.id).toBe('t-4');
    expect(isSidebarCollapsed()).toBe(true);
    expect(document.querySelector('[data-testid="sidebar-rail"]')).not.toBeNull();
    setSidebarCollapsed(false);

    setEntryExpanded('proj-int', false);
    await waitFor(() => expect(getSidebarJumpThreadIds()).toEqual(['t-4', 't-5']));
    await jump('1');
    expect(pane.thread?.id).toBe('t-4');

    setThreadFilterQuery('Thread Five');
    await waitFor(() => expect(getSidebarJumpThreadIds()).toEqual(['t-5']));
    await jump('1');
    await waitFor(() => expect(pane.thread?.id).toBe('t-5'));

    setThreadFilterQuery('nothing matches');
    await waitFor(() => expect(getSidebarJumpThreadIds()).toEqual([]));
    await jump('1');
    expect(pane.thread?.id).toBe('t-5');

    setEntryExpanded('proj-int', true);
    setThreadFilterQuery('Unpinned');
    await waitFor(() => expect(document.querySelector('[data-sidebar-thread-id="unpinned"]')).not.toBeNull());
    expect(getSidebarJumpThreadIds()).toEqual([]);
    await jump('1');
    expect(pane.thread?.id).toBe('t-5');
  });

  it('a collapsed sidebar numbers the same pins the expanded sidebar renders', async () => {
    const projects: Project[] = ['proj-int', 'proj-next'].map((id, index) => ({
      id, name: id, path: `/tmp/project-${index}`, sortPosition: index,
      createdAt: 0, updatedAt: 0, archived: false,
    }));
    const threads: Thread[] = [
      makeIntegrationThread({ id: 't-1', title: 'Thread One', pinnedAt: 1, updatedAt: 100 }),
      makeIntegrationThread({ id: 't-2', title: 'Thread Two', pinnedAt: 1, updatedAt: 90 }),
      makeIntegrationThread({ id: 'back', title: 'Back Burner', pinnedAt: 1, pinGroup: 1 }),
      makeIntegrationThread({ id: 'unpinned', title: 'Unpinned' }),
      makeIntegrationThread({ id: 't-4', title: 'Thread Four', pinnedAt: 1, projectId: 'proj-next', updatedAt: 70 }),
      makeIntegrationThread({ id: 't-5', title: 'Thread Five', pinnedAt: 1, projectId: 'proj-next', updatedAt: 60 }),
    ];
    await mountBareApp(threads, projects);
    await waitForThreadStore(threads.length);
    await loadKeybindingsFromMock([{ key: 'mod+2', command: 'thread.jump.2' }]);
    const paneMod = await import('../../lib/stores/panes.svelte');
    const pane = paneMod.ensureMainPane();

    async function expectCollapsedMatches(expected: string[]) {
      setSidebarCollapsed(false);
      await waitFor(() => expect(getSidebarJumpThreadIds()).toEqual(expected));
      setSidebarCollapsed(true);
      await flush();
      expect(getSidebarJumpThreadIds()).toEqual([]);
      expect(sidebarJumpThreadIds(pane)).toEqual(expected);
    }

    await expectCollapsedMatches(['t-1', 't-2', 't-4', 't-5']);
    await fireEvent.keyDown(window, { key: '2', metaKey: true });
    await fireEvent.keyDown(window, { key: '2', ctrlKey: true });
    await flush(15);
    await waitFor(() => expect(pane.thread?.id).toBe('t-2'));
    expect(isSidebarCollapsed()).toBe(true);

    // A folded project still shows its focused front-burner pin.
    setEntryExpanded('proj-int', false);
    await expectCollapsedMatches(['t-2', 't-4', 't-5']);

    // A search opens every project with a matching row.
    setThreadFilterQuery('Thread One');
    await expectCollapsedMatches(['t-1']);
  });

  it('mod+1..9 jumps while the composer textarea is focused', async () => {
    const threads: Thread[] = [
      makeIntegrationThread({ id: 't-1', title: 'Thread One', pinnedAt: 1 }),
      makeIntegrationThread({ id: 't-2', title: 'Thread Two', pinnedAt: 1 }),
      makeIntegrationThread({ id: 't-3', title: 'Thread Three', pinnedAt: 1 }),
    ];
    const rendered = await mountBareApp(threads);
    await waitForThreadStore(threads.length);
    await loadKeybindingsFromMock([
      { key: 'mod+1', command: 'thread.jump.1' },
      { key: 'ctrl+alt+2', command: 'thread.jump.2' },
      { key: 'mod+3', command: 'thread.jump.3' },
    ]);

    const paneMod = await import('../../lib/stores/panes.svelte');
    const pane = paneMod.ensureMainPane();
    await pane.switchThread(threads[0]);
    setPaneLayoutItemsForTest([{ id: 'main', paneId: 'main', kind: 'thread', widthPx: 1 }]);
    await flush(15);

    const input = rendered.getByLabelText('Message Input') as HTMLTextAreaElement;
    input.focus();
    await fireEvent.keyDown(input, { key: '2', ctrlKey: true, altKey: true });
    await flush(15);

    await waitFor(() => expect(pane.thread?.id).toBe('t-2'));
  });

  // Regression: pane navigation/management chords used to be eaten by the
  // editable bail-out. The default pane-nav chords are alt+h/l so macOS
  // Option+Arrow remains available for normal word-motion.
  it('default pane focus / move / close chords fire while the composer textarea is focused', async () => {
    const threads: Thread[] = [
      makeIntegrationThread({ id: 't-1', title: 'Thread One' }),
      makeIntegrationThread({ id: 't-2', title: 'Thread Two' }),
    ];
    const rendered = await mountBareApp(threads);
    await waitForThreadStore(threads.length);
    await loadKeybindingsFromMock([
      { key: 'alt+h', command: 'pane.focusLeft' },
      { key: 'alt+shift+l', command: 'pane.moveRight' },
      { key: 'mod+w', command: 'pane.close', when: '!terminalFocus' },
    ]);

    const panesMod = await import('../../lib/stores/panes.svelte');
    const layoutMod = await import('../../lib/stores/paneLayout.svelte');
    const main = panesMod.ensureMainPane();
    await main.switchThread(threads[0]);
    const secondary = panesMod.createPane('secondary');
    secondary.replaceThread(threads[1]);
    layoutMod.setPaneLayoutItemsForTest([
      { id: 'main', paneId: 'main', kind: 'thread', widthPx: 1 },
      { id: 'secondary', paneId: 'secondary', kind: 'thread', widthPx: 1 },
    ]);
    panesMod.focusPane('secondary');
    await flush(15);

    // With two panes mounted there are two composer textareas; either is
    // fine as the event target since handleGlobalKeydown reads its
    // `editable` predicate off `ev.target` only.
    const input = rendered.getAllByLabelText('Message Input')[0] as HTMLTextAreaElement;
    input.focus();
    input.value = 'alpha beta';
    input.setSelectionRange(input.value.length, input.value.length);

    const focusedBeforeArrow = panesMod.getFocusedPaneId();
    await fireEvent.keyDown(input, { key: 'ArrowLeft', altKey: true });
    await flush();
    expect(panesMod.getFocusedPaneId()).toBe(focusedBeforeArrow);
    expect(input.selectionStart).toBe(6);
    expect(input.selectionEnd).toBe(6);

    await fireEvent.keyDown(input, { key: 'h', altKey: true });
    await flush();
    await waitFor(() => expect(panesMod.getFocusedPaneId()).toBe('main'));

    // alt+shift+l should move the focused pane (reorder).
    panesMod.focusPane('main');
    await flush();
    await fireEvent.keyDown(input, { key: 'l', altKey: true, shiftKey: true });
    await flush();
    await waitFor(() =>
      expect(layoutMod.getPaneLayoutItems().map((item) => item.paneId)).toEqual([
        'secondary',
        'main',
      ]),
    );

    // mod+w should close the focused pane.
    await fireEvent.keyDown(input, { key: 'w', ctrlKey: true });
    await fireEvent.keyDown(input, { key: 'w', metaKey: true });
    await flush();
    await waitFor(() =>
      expect(layoutMod.getPaneLayoutItems().map((item) => item.paneId)).toEqual(['secondary']),
    );
  });

  it('pane focus can be rebound to alt+arrow without changing dispatcher code', async () => {
    const threads: Thread[] = [
      makeIntegrationThread({ id: 't-1', title: 'Thread One' }),
      makeIntegrationThread({ id: 't-2', title: 'Thread Two' }),
    ];
    const rendered = await mountBareApp(threads);
    await waitForThreadStore(threads.length);
    await loadKeybindingsFromMock([
      {
        key: 'alt+arrowleft',
        command: 'pane.focusLeft',
        defaultId: 'pane.focusLeft.vim',
        defaultKey: 'alt+h',
      },
    ]);

    const panesMod = await import('../../lib/stores/panes.svelte');
    const layoutMod = await import('../../lib/stores/paneLayout.svelte');
    const main = panesMod.ensureMainPane();
    await main.switchThread(threads[0]);
    const secondary = panesMod.createPane('secondary');
    secondary.replaceThread(threads[1]);
    layoutMod.setPaneLayoutItemsForTest([
      { id: 'main', paneId: 'main', kind: 'thread', widthPx: 1 },
      { id: 'secondary', paneId: 'secondary', kind: 'thread', widthPx: 1 },
    ]);
    panesMod.focusPane('secondary');
    await flush(15);

    const input = rendered.getAllByLabelText('Message Input')[0] as HTMLTextAreaElement;
    input.focus();

    await fireEvent.keyDown(input, { key: 'ArrowLeft', altKey: true });
    await flush();
    await waitFor(() => expect(panesMod.getFocusedPaneId()).toBe('main'));
  });

  // Regression: pressing alt+h from a textarea should not only flip the
  // pane focus indicator but also move DOM focus to the newly focused
  // pane's composer — otherwise the user's next keystroke still lands in
  // the previously focused pane and the chord feels like a no-op.
  it('alt+h moves DOM focus to the newly focused pane composer', async () => {
    const threads: Thread[] = [
      makeIntegrationThread({ id: 't-1', title: 'Thread One' }),
      makeIntegrationThread({ id: 't-2', title: 'Thread Two' }),
    ];
    const rendered = await mountBareApp(threads);
    await waitForThreadStore(threads.length);
    await loadKeybindingsFromMock([
      { key: 'alt+h', command: 'pane.focusLeft', when: '!terminalFocus' },
    ]);

    const panesMod = await import('../../lib/stores/panes.svelte');
    const layoutMod = await import('../../lib/stores/paneLayout.svelte');
    const main = panesMod.ensureMainPane();
    await main.switchThread(threads[0]);
    const secondary = panesMod.createPane('secondary');
    secondary.replaceThread(threads[1]);
    layoutMod.setPaneLayoutItemsForTest([
      { id: 'main', paneId: 'main', kind: 'thread', widthPx: 1 },
      { id: 'secondary', paneId: 'secondary', kind: 'thread', widthPx: 1 },
    ]);
    panesMod.focusPane('secondary');
    await flush(15);

    // Focus the SECONDARY pane's composer textarea — alt+h should move pane
    // focus AND DOM focus to the MAIN pane's composer.
    const secondaryPaneEl = rendered.container.querySelector<HTMLElement>(
      '[data-pane-id="secondary"]',
    );
    expect(secondaryPaneEl).not.toBeNull();
    const secondaryInput = secondaryPaneEl!.querySelector<HTMLTextAreaElement>(
      'textarea[aria-label="Message Input"]',
    )!;
    secondaryInput.focus();
    expect(document.activeElement).toBe(secondaryInput);

    await fireEvent.keyDown(secondaryInput, { key: 'h', altKey: true });
    await flush();

    await waitFor(() => expect(panesMod.getFocusedPaneId()).toBe('main'));
    const mainPaneEl = rendered.container.querySelector<HTMLElement>(
      '[data-pane-id="main"]',
    )!;
    const mainInput = mainPaneEl.querySelector<HTMLTextAreaElement>(
      'textarea[aria-label="Message Input"]',
    )!;
    await waitFor(() => expect(document.activeElement).toBe(mainInput));
  });

  // A chord claimed in the browser pane's native page arrives as an
  // `accelerator` event, keyboard focus already handed to the app by the
  // engine. The command puts DOM focus in its own input, and its close
  // returns it to the element that held it when the chord arrived, in the
  // app; the page gets keyboard focus back only from a click.
  it('a chord claimed in the browser page focuses the surface it opens, and its close stays in the app', async () => {
    const thread = makeIntegrationThread({ id: 't-browser', title: 'Browsing' });
    const page = { id: 'page-1', url: 'https://example.test/', title: 'Example', canGoBack: false, canGoForward: false };
    const state = { kind: 'state', threadId: thread.id, activePageId: page.id, visible: true, pages: [page], findMode: 'bar' };
    setBindingMock('BrowserCompanionPaneAttach', async () => ({ id: 'mount-1', state }));
    setBindingMock('BrowserCompanionPaneDetach', async () => undefined);
    setBindingMock('BrowserCompanionPaneRect', async () => undefined);
    setBindingMock('BrowserCompanionDo', async () => state);
    setBindingMock('BrowserCompanionFind', async (_thread: string, action: { kind: string; query?: string; mount: string; seq: number }) => ({
      pageId: page.id, incarnation: 1, mount: action.mount, seq: action.seq, document: 1, session: 1,
      active: action.kind !== 'stop', query: action.query ?? '', found: false, matches: 0, current: -1, capped: false,
    }));
    const rendered = await mountBareApp([thread]);
    await fireEvent.click(rendered.getAllByText(thread.title)[0]);
    await flush(15);
    await loadKeybindingsFromMock([
      { key: 'mod+k', command: 'palette.open' },
      { key: 'mod+f', command: 'find.in-pane' },
      { key: 'escape', command: 'find.close' },
    ]);
    const { applyBrowserCompanionState } = await import('../../lib/stores/browserCompanion.svelte');
    const { isMacPlatform } = await import('../../lib/utils/platform');
    applyBrowserCompanionState(state as never);
    const { hasPaneFindProvider } = await import('../../lib/stores/paneFind.svelte');
    // The pane registers its find once its mount is attached, after the
    // pane's lazy chunk loads. Importing the chunk here waits for the same
    // load the pane started, however long it takes.
    await import('../../lib/components/browser/BrowserPane.svelte');
    await waitFor(() => expect(hasPaneFindProvider('browser-main')).toBe(true));
    const chord = (key: string) => ({ key, ...(isMacPlatform() ? { meta: true } : { ctrl: true }) });
    const composer = rendered.container.querySelector<HTMLTextAreaElement>('textarea[aria-label="Message Input"]')!;
    composer.focus();
    expect(document.activeElement).toBe(composer);

    applyBrowserCompanionState({ kind: 'accelerator', threadId: thread.id, mount: 'mount-1', accelerator: chord('f') } as never);
    const findInput = await waitFor(() => rendered.getByTestId('pane-find-input'));
    await waitFor(() => expect(document.activeElement).toBe(findInput));
    await fireEvent.keyDown(findInput, { key: 'Escape' });
    await waitFor(() => expect(rendered.queryByTestId('pane-find-bar')).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(composer));

    applyBrowserCompanionState({ kind: 'accelerator', threadId: thread.id, mount: 'mount-1', accelerator: chord('k') } as never);
    await waitFor(() => expect(rendered.getByTestId('command-palette-input')).toBeInTheDocument());
    const list = document.querySelector<HTMLElement>('#palette-listbox');
    await waitFor(() => expect(document.activeElement).toBe(list));
    await fireEvent.keyDown(rendered.getByTestId('command-palette-input'), { key: 'Escape' });
    await waitFor(() => expect(rendered.queryByTestId('command-palette-backdrop')).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(composer));
  });

  it('thread.jump.group stays out of the palette without Mod, guards Esc against thread.interrupt, and handles stale/truncated/compact overlays', async () => {
    const groups: ThreadGroup[] = [
      { id: 'grp-big', projectId: 'proj-int', name: 'Big Group', createdAt: 1, updatedAt: 200 },
      { id: 'grp-beta', projectId: 'proj-int', name: 'Beta Group', createdAt: 2, updatedAt: 100 },
    ];
    // 9 members in grp-big exceeds THREAD_PREVIEW_LIMIT (8), exercising the
    // truncated ("Show N More") overlay path alongside collapsed-sidebar and compact.
    const threads: Thread[] = [
      makeIntegrationThread({ id: 'pin-1', title: 'Top Pin', pinnedAt: 1, updatedAt: 900 }),
      ...Array.from({ length: 9 }, (_, i) =>
        makeIntegrationThread({
          id: `big-${i + 1}`,
          title: `Big ${i + 1}`,
          groupId: 'grp-big',
          updatedAt: 800 - i * 10,
        }),
      ),
      makeIntegrationThread({ id: 'b-1', title: 'Beta One', groupId: 'grp-beta', updatedAt: 100 }),
    ];
    const rendered = await mountBareApp(threads, undefined, groups);
    await waitForThreadStore(threads.length);
    await loadKeybindingsFromMock([
      { key: 'mod+1', command: 'thread.jump.1' },
      { key: 'mod+9', command: 'thread.jump.9' },
      { key: 'mod+g', command: 'thread.jump.group', when: '!terminalFocus && !paletteOpen && !anyModalOpen' },
      { key: 'escape', command: 'thread.interrupt', when: 'hasActiveThread && !anyModalOpen' },
    ]);
    await waitFor(() => expect(document.querySelectorAll('[data-sidebar-group-id]')).toHaveLength(2));

    const paneMod = await import('../../lib/stores/panes.svelte');
    const pane = paneMod.ensureMainPane();
    await pane.switchThread(threads[1]); // big-1
    setPaneLayoutItemsForTest([{ id: 'main', paneId: 'main', kind: 'thread', widthPx: 1 }]);
    paneMod.focusPane('main');
    await flush(15);

    async function pressMod(key: string) {
      await fireEvent.keyDown(window, { key, metaKey: true });
      await fireEvent.keyDown(window, { key, ctrlKey: true });
      await flush(10);
    }

    async function releaseMod() {
      await fireEvent.keyUp(window, { key: 'Meta' });
      await fireEvent.keyUp(window, { key: 'Control' });
      await flush(5);
    }

    // 1. Without Mod held, thread.jump.group is absent from offeredCommands
    // and cannot leave group mode stuck.
    expect(offeredCommands(makeCommandContext(pane, {})).some((cmd) => cmd.id === 'thread.jump.group')).toBe(false);

    // 2. Truncated group (9 members > preview limit 8): overlay appears so
    // member #9 is visible and jumpable, and Esc cancels without firing thread.interrupt.
    const interrupt = vi.fn();
    registerCommand({ id: 'thread.interrupt', label: 'Interrupt', editableReachable: true, run: interrupt });

    await fireEvent.keyDown(window, { key: 'Control' });
    await pressMod('g');
    expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'grp-big' });
    expect(rendered.getByTestId('group-jump-overlay').getAttribute('data-jump-mode')).toBe('group-threads');
    expect(rendered.getAllByTestId('group-jump-overlay-item')).toHaveLength(9);

    await pressMod('9');
    await waitFor(() => expect(pane.thread?.id).toBe('big-9'));

    const esc = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    window.dispatchEvent(esc);
    await flush(5);
    expect(esc.defaultPrevented).toBe(true);
    expect(getJumpMode()).toEqual({ kind: 'pins' });
    expect(rendered.queryByTestId('group-jump-overlay')).toBeNull();
    expect(interrupt).not.toHaveBeenCalled();

    // 3. Stale group deleted mid-hold while sidebar is collapsed falls back
    // cleanly to top-level pin jump on Mod+1 instead of leaving digits dead.
    setSidebarCollapsed(true);
    await flush(5);
    await fireEvent.keyDown(window, { key: 'Control' });
    await pressMod('g');
    expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'grp-big' });

    deleteThreadGroupLocal('grp-big');
    await flush(5);
    await pressMod('1');
    await waitFor(() => expect(pane.thread?.id).toBe('pin-1'));
    expect(getJumpMode()).toEqual({ kind: 'pins' });
    await releaseMod();
    setSidebarCollapsed(false);

    // 4. Compact layout: on the thread screen (list hidden), Mod+G shows the
    // overlay; on the list screen, covered pane does not hijack group selection.
    setCompactLayoutForTest(true);
    try {
      await paneMod.openThreadFromNavigation(threads[10], pane); // b-1 in grp-beta
      showCompactThread();
      noteCompactPaneShown('main');
      await flush(10);
      await fireEvent.keyDown(window, { key: 'Control' });
      await pressMod('g');
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'grp-beta' });
      expect(rendered.getByTestId('group-jump-overlay').getAttribute('data-jump-mode')).toBe('group-threads');
      await releaseMod();

      showCompactList();
      await flush(5);
      await fireEvent.keyDown(window, { key: 'Control' });
      await pressMod('g');
      expect(getJumpMode()).toEqual({ kind: 'groups' });
      await releaseMod();
    } finally {
      noteCompactPaneShown(null);
      setCompactLayoutForTest(false);
    }
  });

  it('Mod+G is a clean no-op when no groups exist', async () => {
    const threads: Thread[] = [
      makeIntegrationThread({ id: 'pin-1', title: 'Top Pin', pinnedAt: 1 }),
    ];
    const rendered = await mountBareApp(threads);
    await waitForThreadStore(threads.length);
    await loadKeybindingsFromMock([
      { key: 'mod+1', command: 'thread.jump.1' },
      { key: 'mod+g', command: 'thread.jump.group', when: '!terminalFocus && !paletteOpen && !anyModalOpen' },
    ]);

    await fireEvent.keyDown(window, { key: 'Control' });
    await fireEvent.keyDown(window, { key: 'g', metaKey: true });
    await fireEvent.keyDown(window, { key: 'g', ctrlKey: true });
    await flush(5);

    expect(getJumpMode()).toEqual({ kind: 'pins' });
    expect(rendered.queryByTestId('group-jump-overlay')).toBeNull();
  });
});
