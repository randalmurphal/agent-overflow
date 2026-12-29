// The full sidebar peek in real Chromium: where it paints, what it tells the
// airspace registry, and what holds it open or closes it. Timing lives in
// sidebarPeek.test.ts; the rail and the peeks its tiles open in
// SidebarRail.browser.test.ts; the pointer paths run end to end in
// e2e/tests/sidebar-peek.spec.ts.
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';
import { page, server } from 'vitest/browser';
import { tick } from 'svelte';
import '../../../app.css';
import Sidebar from './Sidebar.svelte';
import { PEEK_LEAVE_GRACE_MS } from '../../pageTiming';
import {
  closeSidebarPeek,
  openSidebarPeek,
  setSidebarWidth,
  sidebarPresentation,
  toggleSidebarCollapsed,
} from '../../stores/sidebarLayout.svelte';
import { getThreadFilterQuery, setThreadFilterQuery } from '../../stores/threadFilter.svelte';
import { airspaceIntersects, airspaceSurfaces } from '../../utils/paneAirspace.svelte';
import { portalToBodyAnchored } from '../../utils/popoverOwnership';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { setAppShellWidth } from '../../stores/layoutMetrics.svelte';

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
  setSidebarWidth(300);
  toggleSidebarCollapsed();
});

afterEach(() => {
  vi.useRealTimers();
  shell.remove();
});

async function mountPeek(): Promise<HTMLElement> {
  render(Sidebar, { target: shell, props: { pane: null } });
  shell.append(paneArea);
  openSidebarPeek();
  await tick();
  const panel = shell.querySelector<HTMLElement>('[data-testid="sidebar-peek"]');
  expect(panel).not.toBeNull();
  return panel!;
}

async function mountDocked(): Promise<HTMLElement> {
  toggleSidebarCollapsed();
  render(Sidebar, { target: shell, props: { pane: null } });
  await tick();
  return shell.querySelector<HTMLElement>('[data-testid="sidebar"]')!;
}

/** Where the peek's own content lives, for a surface a test opens from it. */
function contents(panel: HTMLElement): HTMLElement {
  return panel.querySelector<HTMLElement>('[data-testid="sidebar-sections"]')!;
}

/** Opens the peek's search field, focused. */
async function openSearch(panel: HTMLElement): Promise<HTMLInputElement> {
  panel.querySelector<HTMLElement>('[data-testid="sidebar-search-button"]')!.click();
  await tick();
  await tick();
  const input = panel.querySelector('input')!;
  expect(document.activeElement).toBe(input);
  return input;
}

function leave(panel: HTMLElement): void {
  panel.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }));
}

describe('sidebar peek', () => {
  it('covers the rail from the shell edge at the preferred width, over the panes, without moving them', async () => {
    render(Sidebar, { target: shell, props: { pane: null } });
    shell.append(paneArea);
    await tick();
    const paneLeftBefore = paneArea.getBoundingClientRect().left;
    openSidebarPeek();
    await tick();
    const panel = shell.querySelector<HTMLElement>('[data-testid="sidebar-peek"]')!;
    // Held by its search until its entrance is over.
    await openSearch(panel);
    await waitFor(() => expect(getComputedStyle(panel).opacity).toBe('1'));
    const rect = panel.getBoundingClientRect();
    const rail = shell.querySelector<HTMLElement>('[data-testid="sidebar-rail"]')!.getBoundingClientRect();
    expect(rect.left).toBe(0);
    expect(rect.width).toBe(300);
    expect(rect.left).toBeLessThanOrEqual(rail.left);
    expect(rect.right).toBeGreaterThan(rail.right);
    expect(paneArea.getBoundingClientRect().left).toBe(paneLeftBefore);
    // The panes lie under the peek, not over it.
    const probe = document.elementFromPoint(rail.right + 20, rect.height / 2);
    expect(panel.contains(probe)).toBe(true);
    expect(getComputedStyle(panel).backgroundColor).not.toBe('rgba(0, 0, 0, 0)');
  });

  it('hides a native view it covers without counting as an open overlay', async () => {
    const panel = await mountPeek();
    const pane = paneArea.getBoundingClientRect();
    const covered = { left: pane.left, top: pane.top, right: pane.left + 50, bottom: pane.bottom };
    expect(airspaceIntersects(covered)).toBe(true);
    expect(airspaceSurfaces()).toHaveLength(0);
    panel.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    await tick();
    expect(airspaceIntersects(covered)).toBe(false);
  });

  it('Escape closes it from inside unless something inside claimed the press', async () => {
    const panel = await mountPeek();
    const claimed = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    panel.firstElementChild!.addEventListener('keydown', (e) => e.preventDefault(), { once: true });
    panel.firstElementChild!.dispatchEvent(claimed);
    await tick();
    expect(sidebarPresentation()).toBe('peek');

    const press = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    panel.firstElementChild!.dispatchEvent(press);
    await tick();
    expect(press.defaultPrevented).toBe(true);
    expect(sidebarPresentation()).toBe('rail');
  });

  it.each([
    ['isComposing', { isComposing: true }],
    ['the IME key code', { keyCode: 229 }],
  ])('an Escape that ends an IME composition stays in the search (%s)', async (_name, ime) => {
    const input = await openSearch(await mountPeek());
    setThreadFilterQuery('bug');
    // Where the thread's Interrupt listens.
    const onWindow = vi.fn();
    window.addEventListener('keydown', onWindow);
    onTestFinished(() => window.removeEventListener('keydown', onWindow));
    const composing = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true, ...ime });
    input.dispatchEvent(composing);
    await tick();
    expect(onWindow).not.toHaveBeenCalled();
    expect(composing.defaultPrevented).toBe(false);
    expect(sidebarPresentation()).toBe('peek');
    expect(input.value).toBe('bug');
    expect(document.activeElement).toBe(input);
    const press = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    input.dispatchEvent(press);
    await tick();
    expect(press.defaultPrevented).toBe(true);
    expect(sidebarPresentation()).toBe('rail');
    expect(getThreadFilterQuery()).toBe('');
  });

  it('a press on the list beside an empty search field lands, and the field goes after it', async () => {
    const panel = await mountPeek();
    const input = await openSearch(panel);
    await waitFor(() => expect(getComputedStyle(panel).opacity).toBe('1'));
    // Shorter than the field, so a list that moved up mid-press would leave
    // the pointer off it.
    const row = document.createElement('button');
    row.textContent = 'row';
    row.style.cssText = 'display:block;height:20px';
    const clicked = vi.fn();
    row.addEventListener('click', clicked);
    contents(panel).prepend(row);
    await page.elementLocator(row).click();
    expect(clicked).toHaveBeenCalledOnce();
    await waitFor(() => expect(input.isConnected).toBe(false));
  });

  it('a tap on the list lands too: its mousedown comes after its pointerup', async () => {
    const panel = await mountPeek();
    const input = await openSearch(panel);
    const row = document.createElement('button');
    contents(panel).prepend(row);
    let shownAtClick: boolean | null = null;
    row.addEventListener('click', () => { shownAtClick = input.isConnected; });
    const send = (event: Event) => row.dispatchEvent(event);
    send(new PointerEvent('pointerdown', { pointerType: 'touch', bubbles: true }));
    send(new PointerEvent('pointerup', { pointerType: 'touch', bubbles: true }));
    send(new MouseEvent('mousedown', { bubbles: true }));
    input.blur();
    await tick();
    send(new MouseEvent('mouseup', { bubbles: true }));
    send(new MouseEvent('click', { bubbles: true }));
    expect(shownAtClick).toBe(true);
    await waitFor(() => expect(input.isConnected).toBe(false));
  });

  it('a press the window lost focus under is over: the field in use stays, one left then goes', async () => {
    const panel = await mountDocked();
    const input = await openSearch(panel);
    const interrupt = async () => {
      window.dispatchEvent(new Event('blur'));
      await new Promise((resolve) => setTimeout(resolve, 0));
      await tick();
    };
    panel.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    await interrupt();
    expect(input.isConnected).toBe(true);
    expect(document.activeElement).toBe(input);
    // The mouseup went to another window: leaving by keyboard is not a press.
    input.blur();
    await tick();
    expect(input.isConnected).toBe(false);

    const again = await openSearch(panel);
    panel.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    again.blur();
    await tick();
    expect(again.isConnected).toBe(true);
    await interrupt();
    expect(again.isConnected).toBe(false);
  });

  it('takes the rail it covers out of reach, and gives focus back into it', async () => {
    await mountPeekAgain();
    closeSidebarPeek();
    await tick();
    const rail = shell.querySelector<HTMLElement>('[data-testid="sidebar-rail"]')!;
    const opener = rail.querySelector<HTMLElement>('[data-testid="sidebar-rail-search"]')!;
    expect(rail.inert).toBe(false);
    opener.focus();
    opener.click();
    await tick();
    await tick();
    const input = shell.querySelector<HTMLInputElement>('[data-testid="sidebar-thread-search"]')!;
    expect(document.activeElement).toBe(input);
    expect(rail.inert).toBe(true);
    // Let the browser settle the focus of what just went inert.
    await new Promise((resolve) => { requestAnimationFrame(() => requestAnimationFrame(resolve)); });
    expect(document.activeElement).toBe(input);
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    await tick();
    expect(rail.inert).toBe(false);
    expect(document.activeElement).toBe(opener);
  });

  it('stays while focus or a menu it opened holds it, and closes when they let go', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    const panel = await mountPeek();
    const input = await openSearch(panel);
    leave(panel);
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(sidebarPresentation()).toBe('peek');

    // A context menu rendered inside the peek, portaled to <body>.
    const menu = document.createElement('div');
    menu.setAttribute('data-context-menu', '');
    contents(panel).append(menu);
    portalToBodyAnchored(menu);
    input.blur();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(sidebarPresentation()).toBe('peek');

    menu.remove();
    leave(panel);
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(sidebarPresentation()).toBe('rail');
  });

  it('a drag that leaves hides it but keeps the dragged row mounted until dragend', async () => {
    const panel = await mountPeek();
    const source = contents(panel);
    source.dispatchEvent(new DragEvent('dragstart', { bubbles: true }));
    paneArea.dispatchEvent(new DragEvent('dragover', { bubbles: true }));
    await tick();
    expect(getComputedStyle(panel).opacity).toBe('0');
    expect(getComputedStyle(panel).pointerEvents).toBe('none');
    expect(source.isConnected).toBe(true);
    expect(sidebarPresentation()).toBe('peek');
    source.dispatchEvent(new DragEvent('dragend', { bubbles: true }));
    await tick();
    expect(sidebarPresentation()).toBe('rail');
  });

  it('closes at once when the window loses focus, unless a dialog it opened is up', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    const panel = await mountPeek();
    // A dialog opened from a row in the peek (AddProjectModal, a delete
    // confirmation), portaled to <body>.
    const dialog = document.createElement('div');
    dialog.setAttribute('data-modal-host', '');
    contents(panel).append(dialog);
    portalToBodyAnchored(dialog);
    window.dispatchEvent(new Event('blur'));
    await tick();
    expect(sidebarPresentation()).toBe('peek');
    expect(dialog.isConnected).toBe(true);

    // The dialog closing lets the peek go after the grace.
    dialog.remove();
    leave(panel);
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(sidebarPresentation()).toBe('rail');

    await mountPeekAgain();
    window.dispatchEvent(new Event('blur'));
    await tick();
    expect(sidebarPresentation()).toBe('rail');
  });

  it('a drag ends even when an in-sidebar drop unmounted the dragged row first', async () => {
    for (const ending of ['drop', 'cancelled'] as const) {
      const panel = await mountPeekAgain();
      const row = document.createElement('div');
      contents(panel).append(row);
      row.dispatchEvent(new DragEvent('dragstart', { bubbles: true }));
      paneArea.dispatchEvent(new DragEvent('dragover', { bubbles: true }));
      await tick();
      expect(getComputedStyle(panel).opacity, ending).toBe('0');
      // The drop target rearranged the list: the row is gone, and its
      // dragend reaches nothing.
      row.remove();
      if (ending === 'drop') paneArea.dispatchEvent(new DragEvent('drop', { bubbles: true }));
      else window.dispatchEvent(new PointerEvent('pointermove', { pointerType: 'mouse' }));
      await tick();
      expect(sidebarPresentation(), ending).toBe('rail');
    }
  });

  it('a drop inside it holds it under the resting pointer until the pointer moves away', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    for (const firstMove of ['inside', 'outside'] as const) {
      const panel = await mountPeekAgain();
      const list = contents(panel);
      const row = document.createElement('div');
      const group = document.createElement('div');
      list.append(row, group);
      panel.dispatchEvent(new PointerEvent('pointerenter', { pointerType: 'mouse' }));
      // The drag's start cancels the pointer, which leaves the peek.
      row.dispatchEvent(new DragEvent('dragstart', { bubbles: true }));
      leave(panel);
      group.dispatchEvent(new DragEvent('dragover', { bubbles: true }));
      group.dispatchEvent(new DragEvent('drop', { bubbles: true }));
      row.dispatchEvent(new DragEvent('dragend', { bubbles: true }));
      vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 4);
      await tick();
      expect(sidebarPresentation(), firstMove).toBe('peek');
      // The first move says where the pointer is; from then on the peek's
      // own boundary events report it.
      (firstMove === 'inside' ? group : paneArea)
        .dispatchEvent(new PointerEvent('pointermove', { pointerType: 'mouse', bubbles: true }));
      vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
      await tick();
      expect(sidebarPresentation(), firstMove).toBe(firstMove === 'inside' ? 'peek' : 'rail');
      row.remove();
      group.remove();
    }
  });

  it('docked and peek are one body: a dialog it opened survives the window narrowing and widening', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    toggleSidebarCollapsed();
    setAppShellWidth(1600);
    render(Sidebar, { target: shell, props: { pane: null } });
    shell.append(paneArea);
    await tick();
    const body = shell.querySelector<HTMLElement>('[data-testid="sidebar"]')!;
    expect(sidebarPresentation()).toBe('docked');
    const dialog = document.createElement('div');
    dialog.setAttribute('data-modal-host', '');
    contents(body).append(dialog);
    portalToBodyAnchored(dialog);

    // Narrowed past the floor: the body lays over the panes, dialog and all.
    setAppShellWidth(600);
    await tick();
    expect(sidebarPresentation()).toBe('peek');
    expect(shell.querySelector('[data-testid="sidebar-peek"]')).toBe(body);
    expect(shell.querySelector('[data-testid="sidebar-rail"]')).not.toBeNull();
    expect(dialog.isConnected).toBe(true);
    // Widened back: docked again, the same body.
    setAppShellWidth(1600);
    await tick();
    expect(sidebarPresentation()).toBe('docked');
    expect(shell.querySelector('[data-testid="sidebar"]')).toBe(body);
    expect(dialog.isConnected).toBe(true);

    // Narrowed again, the dialog's close lets the peek go.
    setAppShellWidth(600);
    await tick();
    expect(sidebarPresentation()).toBe('peek');
    dialog.remove();
    leave(body);
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(sidebarPresentation()).toBe('rail');
    // With nothing open, narrowing shows the rail.
    setAppShellWidth(1600);
    await tick();
    expect(sidebarPresentation()).toBe('docked');
    setAppShellWidth(600);
    await tick();
    expect(sidebarPresentation()).toBe('rail');
  });

  it('a pointer move before the drag session starts does not end a drag from it', async () => {
    const panel = await mountPeekAgain();
    const row = document.createElement('div');
    contents(panel).append(row);
    row.dispatchEvent(new DragEvent('dragstart', { bubbles: true }));
    // The engine starts the OS drag after dragstart: a move may come first.
    window.dispatchEvent(new PointerEvent('pointermove', { pointerType: 'mouse' }));
    await tick();
    expect(panel.className).toContain('z-[55]');
    paneArea.dispatchEvent(new DragEvent('dragover', { bubbles: true }));
    await tick();
    expect(getComputedStyle(panel).opacity).toBe('0');
    expect(sidebarPresentation()).toBe('peek');
    // Once the session ran, a move says the drag ended unheard.
    window.dispatchEvent(new PointerEvent('pointermove', { pointerType: 'mouse' }));
    await tick();
    expect(sidebarPresentation()).toBe('rail');
    row.remove();
  });

  it('a drag that left it hides every control in it from the pointer', async () => {
    const panel = await mountPeekAgain();
    const list = contents(panel);
    const row = document.createElement('div');
    // A pinned thread's pin sets its own pointer-events.
    const pin = document.createElement('button');
    pin.className = 'pointer-events-auto block w-5 h-5';
    list.append(row, pin);
    expect(getComputedStyle(panel).zIndex).toBe('35');
    const at = pin.getBoundingClientRect();
    const x = at.left + at.width / 2;
    const y = at.top + at.height / 2;
    expect(document.elementFromPoint(x, y)).toBe(pin);
    row.dispatchEvent(new DragEvent('dragstart', { bubbles: true }));
    paneArea.dispatchEvent(new DragEvent('dragover', { bubbles: true }));
    await tick();
    expect(panel.contains(document.elementFromPoint(x, y))).toBe(false);
    row.dispatchEvent(new DragEvent('dragend', { bubbles: true }));
    await tick();
    row.remove();
    pin.remove();
  });

  it('a press outside lets it go when a field holding it went without a focusout (WebKit)', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    const panel = await mountPeekAgain();
    const field = document.createElement('input');
    contents(panel).append(field);
    field.focus();
    leave(panel);
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(sidebarPresentation()).toBe('peek');
    // WebKit drops the focused field with no focusout.
    const swallow = (event: Event) => event.stopImmediatePropagation();
    window.addEventListener('focusout', swallow, true);
    field.remove();
    window.removeEventListener('focusout', swallow, true);
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS * 4);
    await tick();
    expect(sidebarPresentation()).toBe('peek');
    paneArea.dispatchEvent(new PointerEvent('pointerdown', { pointerType: 'mouse', bubbles: true }));
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(sidebarPresentation()).toBe('rail');
  });

  it('Escape gives focus back to where it was before the peek', async () => {
    const outside = document.createElement('button');
    paneArea.append(outside);
    render(Sidebar, { target: shell, props: { pane: null } });
    shell.append(paneArea);
    outside.focus();
    openSidebarPeek();
    await tick();
    const panel = shell.querySelector<HTMLElement>('[data-testid="sidebar-peek"]')!;
    const input = await openSearch(panel);
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    await tick();
    expect(sidebarPresentation()).toBe('rail');
    expect(document.activeElement).toBe(outside);
  });

  it('a button focused by a mouse press does not hold it (a field does: above)', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    const panel = await mountPeek();
    // A row's fold chevron, say.
    const button = document.createElement('button');
    button.textContent = 'fold';
    contents(panel).append(button);
    // A pointer press focuses without :focus-visible.
    await page.elementLocator(button).click();
    // WebKit does not focus a clicked button at all.
    if (server.browser === 'chromium') expect(document.activeElement).toBe(button);
    expect(button.matches(':focus-visible')).toBe(false);
    leave(panel);
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(sidebarPresentation()).not.toBe('peek');
  });

  it('leaving the search for the composer lets it go, with no pointer in it', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    const composer = document.createElement('textarea');
    paneArea.append(composer);
    const panel = await mountPeek();
    await openSearch(panel);
    composer.focus();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    await tick();
    expect(sidebarPresentation()).toBe('rail');
  });
});

async function mountPeekAgain(): Promise<HTMLElement> {
  if (shell.querySelector('[data-testid="sidebar-rail"]') === null) {
    render(Sidebar, { target: shell, props: { pane: null } });
    shell.append(paneArea);
  }
  openSidebarPeek();
  await tick();
  const panel = shell.querySelector<HTMLElement>('[data-testid="sidebar-peek"]');
  expect(panel).not.toBeNull();
  return panel!;
}
