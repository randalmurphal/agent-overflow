import '../../../test/helpers/paneFactory';
import { afterEach, beforeEach, expect, it } from 'vitest';
import { page, userEvent } from 'vitest/browser';
import { render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import '../../../app.css';
import ThreadRow from './ThreadRow.svelte';
import ThreadGroupRow from './ThreadGroupRow.svelte';
import SidebarSettings from '../settings/SidebarSettings.svelte';
import { setShowProviderIcons } from '../../stores/sidebar.svelte';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { updateSetting } from '../../stores/settings.svelte';
import { subscribeJumpHints, trackSidebarJumpRows } from '../../stores/keyboardModifiers.svelte';
import { resetKeybindingsStore, setKeybindingsForTest } from '../../stores/keybindings.svelte';
import { isMacPlatform } from '../../utils/platform';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import type { Thread } from '../../types/models';

const thread: Thread = {
  id: 'row-layout', title: 'Investigate model selection and provider settings '.repeat(5),
  provider: 'codex', model: 'gpt-5.6', mode: 'chat', workspacePath: '/repo', projectPath: '/repo',
  createdAt: 0, updatedAt: Date.now(), archived: false, pinnedAt: 1,
};

beforeEach(() => {
  resetKeybindingsStore();
  document.documentElement.style.fontSize = '16px';
});

afterEach(() => {
  setCompactLayoutForTest(false);
  resetKeybindingsStore();
  document.documentElement.style.removeProperty('font-size');
});

it.each([
  { width: 220, compact: false, fontSize: 16 },
  { width: 320, compact: false, fontSize: 20 },
  { width: 360, compact: true, fontSize: 16 },
])('keeps the row height and trailing controls stable at $width px', async ({ width, compact, fontSize }) => {
  await page.viewport(800, 600);
  setCompactLayoutForTest(compact);
  document.documentElement.style.fontSize = `${fontSize}px`;
  const view = render(ThreadRow, { thread, pane: null });
  view.container.style.width = `${width}px`;
  const row = view.getByTestId('thread-row');
  const title = view.getByTestId('thread-row-title');
  const trailing = view.getByTestId('thread-row-trailing');
  const initial = title.getBoundingClientRect();
  const height = row.getBoundingClientRect().height;
  expect(height).toBe((compact ? 2.25 : 1.5) * fontSize);
  expect(trailing.getBoundingClientRect().left - initial.right).toBeCloseTo(fontSize / 4);
  expect(title.scrollWidth).toBeGreaterThan(title.clientWidth);

  for (let i = 0; i < 2; i++) {
    setShowProviderIcons(true);
    await tick();
    const icon = view.getByTestId('thread-row-provider').getBoundingClientRect();
    const time = view.getByTestId('thread-row-time').getBoundingClientRect();
    // A 12px icon at the default 16px root, in rem.
    expect(icon.height).toBe((12 * fontSize) / 16);
    expect(icon.width).toBe((12 * fontSize) / 16);
    expect(icon.top).toBeGreaterThanOrEqual(row.getBoundingClientRect().top);
    expect(icon.bottom).toBeLessThanOrEqual(row.getBoundingClientRect().bottom);
    expect(icon.left - title.getBoundingClientRect().right).toBeCloseTo(fontSize / 4);
    expect(time.left - icon.right).toBeGreaterThanOrEqual(fontSize / 4);
    const titleWidth = title.getBoundingClientRect().width;

    await page.getByTestId('thread-row').hover();
    const action = view.getByTestId('thread-row-archive');
    await waitFor(() => expect(getComputedStyle(action.parentElement!).opacity).toBe('1'));
    expect(action.getBoundingClientRect().left).toBeGreaterThanOrEqual(icon.right);
    expect(action.getBoundingClientRect().right).toBeLessThanOrEqual(row.getBoundingClientRect().right);
    expect(title.getBoundingClientRect().width).toBe(titleWidth);
    expect(row.getBoundingClientRect().height).toBe(height);
    await page.getByTestId('thread-row').unhover();

    setShowProviderIcons(false);
    await tick();
    expect(view.queryByTestId('thread-row-provider')).toBeNull();
    expect(title.getBoundingClientRect().width).toBe(initial.width);
    expect(row.getBoundingClientRect().height).toBe(height);
  }
});

it('keeps the provider visible beside wide timestamps and shortcut hints', async () => {
  setShowProviderIcons(true);
  await updateSetting('timestampFormat', '12-hour');
  setKeybindingsForTest([{ key: 'ctrl+alt+2', command: 'thread.jump.1' }]);
  const release = subscribeJumpHints();
  const view = render(ThreadRow, { thread, pane: null });
  view.container.style.width = '260px';
  const tracking = trackSidebarJumpRows(view.container);
  try {
    const icon = view.getByTestId('thread-row-provider');
    expect(view.getByTestId('thread-row-time').getBoundingClientRect().left).toBeGreaterThan(icon.getBoundingClientRect().right);
    window.dispatchEvent(new KeyboardEvent('keydown', { key: isMacPlatform() ? 'Meta' : 'Control', bubbles: true }));
    await waitFor(() => expect(view.queryByTestId('thread-row-jump-hint')).not.toBeNull());
    const hint = view.getByTestId('thread-row-jump-hint').getBoundingClientRect();
    expect(hint.left).toBeGreaterThan(icon.getBoundingClientRect().right);
    expect(hint.right).toBeLessThanOrEqual(view.getByTestId('thread-row').getBoundingClientRect().right);
    expect(view.queryByTestId('thread-row-archive')).toBeNull();
    expect(view.getByTestId('thread-row').getBoundingClientRect().height).toBe(24);
  } finally {
    tracking.destroy();
    release();
  }
});

it('uses the tighter trailing gap on group rows without adding a provider icon', () => {
  setShowProviderIcons(true);
  const view = render(ThreadGroupRow, {
    group: { id: 'group', projectId: 'project', name: 'A long group name '.repeat(10), createdAt: 0, updatedAt: Date.now() },
    pane: null, expanded: false, memberCount: 2,
  });
  view.container.style.width = '240px';
  const title = view.getByTestId('thread-group-row-name').getBoundingClientRect();
  // The count span is the trailing slot itself: it carries the same -ml-0.5
  // and min-w-5 as ThreadRow's trailing slot, so the two row kinds align.
  const slot = view.getByTestId('thread-group-row-count').getBoundingClientRect();
  expect(slot.left - title.right).toBe(4);
  expect(slot.width).toBe(20);
  expect(view.queryByTestId('thread-row-provider')).toBeNull();
});

it('reveals unpinned pin and archive only when a descendant has keyboard focus-visible, not on row focus or mouse click, and clears when a focused descendant unmounts', async () => {
  await page.viewport(800, 600);
  setCompactLayoutForTest(false);
  const unpinned: Thread = { ...thread, id: 'row-kb-focus', pinnedAt: undefined };
  setBindingMock('SwitchThread', async () => unpinned);
  setBindingMock('RenameThread', async () => unpinned);
  const view = render(ThreadRow, { thread: unpinned, pane: null });
  view.container.style.width = '260px';

  const row = view.getByTestId('thread-row');
  const pin = view.getByTestId('thread-row-pin');
  const actionWrap = view.getByTestId('thread-row-archive').parentElement as HTMLElement;
  const time = view.getByTestId('thread-row-time');

  // Desktop does not mount the compact row menu button.
  expect(view.queryByTestId('thread-row-menu')).toBeNull();

  // At rest, unpinned pin and archive stay hidden and timestamp stays visible.
  expect(row.hasAttribute('data-row-focus-visible')).toBe(false);
  expect(getComputedStyle(pin).opacity).toBe('0');
  expect(getComputedStyle(actionWrap).opacity).toBe('0');
  expect(getComputedStyle(time).opacity).toBe('1');

  // First Tab lands on the row button itself: matching `:has(:focus-visible)`
  // on main, row focus alone must NOT reveal descendant hover controls.
  await userEvent.tab();
  expect(document.activeElement).toBe(row);
  expect(row.hasAttribute('data-row-focus-visible')).toBe(false);
  expect(getComputedStyle(pin).opacity).toBe('0');
  expect(getComputedStyle(actionWrap).opacity).toBe('0');
  expect(getComputedStyle(time).opacity).toBe('1');

  // Second Tab moves keyboard focus into the descendant pin button: reveals
  // pin + archive and cross-fades the timestamp out.
  await userEvent.tab();
  expect(document.activeElement).toBe(pin);
  await waitFor(() => expect(row.hasAttribute('data-row-focus-visible')).toBe(true));
  await waitFor(() => {
    expect(getComputedStyle(pin).opacity).toBe('1');
    expect(getComputedStyle(actionWrap).opacity).toBe('1');
    expect(getComputedStyle(time).opacity).toBe('0');
  });

  // Shift+Tab back to the row button itself clears data-row-focus-visible.
  await userEvent.tab({ shift: true });
  expect(document.activeElement).toBe(row);
  await waitFor(() => expect(row.hasAttribute('data-row-focus-visible')).toBe(false));
  await waitFor(() => {
    expect(getComputedStyle(pin).opacity).toBe('0');
    expect(getComputedStyle(actionWrap).opacity).toBe('0');
    expect(getComputedStyle(time).opacity).toBe('1');
  });

  // Simulate WebKit removing a focused descendant without dispatching focusout:
  // enter rename (focuses <input> descendant), then press Escape to unmount it.
  await userEvent.dblClick(view.getByTestId('thread-row-title'));
  const renameInput = await waitFor(() => {
    const input = view.container.querySelector('input');
    expect(input).not.toBeNull();
    return input as HTMLInputElement;
  });
  renameInput.focus();
  await userEvent.keyboard('{Escape}');
  await waitFor(() => expect(view.container.querySelector('input')).toBeNull());
  expect(row.hasAttribute('data-row-focus-visible')).toBe(false);

  // Clicking with mouse focuses the row without setting focus-visible, so actions do not stick.
  // Re-query the archive wrapper because inline rename unmounted and remounted it.
  await userEvent.click(view.getByTestId('thread-row-title'));
  await tick();
  expect(row.hasAttribute('data-row-focus-visible')).toBe(false);
  await page.getByTestId('thread-row').unhover();
  const remountedActionWrap = view.getByTestId('thread-row-archive').parentElement as HTMLElement;
  await waitFor(() => {
    expect(getComputedStyle(pin).opacity).toBe('0');
    expect(getComputedStyle(remountedActionWrap).opacity).toBe('0');
  });
});

it('fits the Sidebar settings controls within a compact page', async () => {
  await page.viewport(360, 700);
  setCompactLayoutForTest(true);
  const view = render(SidebarSettings);
  view.container.style.width = '320px';
  for (const control of view.container.querySelectorAll('select, button')) {
    const rect = control.getBoundingClientRect();
    expect(rect.width).toBeGreaterThan(0);
    expect(rect.right).toBeLessThanOrEqual(320);
  }
});

// Chromium blurs a focused field the DOM removes, so the editor's own blur
// save runs as Escape closes it: a cancelled rename must not save there.
it('Escape cancels a thread or group rename without saving what was typed', async () => {
  setBindingMock('SwitchThread', async () => thread);
  const renameThread = setBindingMock('RenameThread', async () => thread);
  const renameGroup = setBindingMock('RenameThreadGroup', async () => undefined);
  const row = render(ThreadRow, { thread, pane: null });
  await userEvent.dblClick(row.getByTestId('thread-row-title'));
  const threadField = await waitFor(() => row.getByRole('textbox', { name: 'Rename Thread' }));
  await userEvent.fill(threadField, 'Typed then cancelled');
  await userEvent.keyboard('{Escape}');
  await waitFor(() => expect(row.queryByRole('textbox', { name: 'Rename Thread' })).toBeNull());
  row.unmount();

  const groupRow = render(ThreadGroupRow, {
    group: { id: 'group', projectId: 'project', name: 'Work', createdAt: 0, updatedAt: 0 },
    pane: null, expanded: false, memberCount: 1,
  });
  await userEvent.dblClick(groupRow.getByTestId('thread-group-row-name'));
  const groupField = await waitFor(() => groupRow.container.querySelector('input')!);
  await userEvent.fill(groupField, 'Typed then cancelled');
  await userEvent.keyboard('{Escape}');
  await waitFor(() => expect(groupRow.container.querySelector('input')).toBeNull());
  await tick();
  expect(renameThread).not.toHaveBeenCalled();
  expect(renameGroup).not.toHaveBeenCalled();
});
