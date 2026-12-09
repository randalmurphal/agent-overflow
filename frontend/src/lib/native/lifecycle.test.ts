// The hardware back stack, rung by rung. The plugin is not here — the
// listener in `installNativeLifecycle` is one line over `answerBackPress`,
// and this suite drives that function directly with the stores a phone
// session would have: the compact layout, a thread pane, a companion,
// and the DOM the strip renders them into.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const lockState = vi.hoisted(() => ({ locked: false }));
vi.mock('./lock', () => ({ isAppLocked: () => lockState.locked }));

import { answerBackPress } from './lifecycle';
import { setStepBackTerminalToggle, stepBack } from '../stores/stepBack';
import { runTerminalToggle } from '../components/terminal/terminalToggle';
import {
  getCompactScreen,
  setCompactLayoutForTest,
  showCompactList,
  showCompactThread,
} from '../stores/layoutMode.svelte';
import { createPane, focusPane } from '../stores/panes.svelte';
import { REVEAL_PANE_EVENT } from '../stores/eventNames';
import {
  resetPaneLayoutForTest,
  setPaneLayoutItemsForTest,
  type PaneLayoutItem,
} from '../stores/paneLayout.svelte';
import {
  installCompanionPanes,
  isCompanionOpen,
  openCompanion,
} from '../stores/companionPanes.svelte';
import { registerPaneBackStep } from '../stores/paneBackSteps';

function threadItem(paneId: string): PaneLayoutItem {
  return { id: paneId, paneId, kind: 'thread', widthPx: 412 };
}

/** The strip as compact renders it: every pane a full-width section, and
 * the one under the strip's centre is the one on screen. happy-dom has no
 * layout, so each section states its own horizontal extent. */
function mountStrip(sections: { paneId: string; kind: string; onScreen: boolean }[]): void {
  const strip = document.createElement('div');
  strip.className = 'compact-screen-thread';
  strip.getBoundingClientRect = () => rect(0, 412);
  for (const { paneId, kind, onScreen } of sections) {
    const section = document.createElement('section');
    section.dataset.paneId = paneId;
    section.dataset.paneKind = kind;
    section.getBoundingClientRect = () => (onScreen ? rect(0, 412) : rect(412, 824));
    strip.appendChild(section);
  }
  document.body.appendChild(strip);
}

function rect(left: number, right: number): DOMRect {
  return { left, right, top: 0, bottom: 800, width: right - left, height: 800, x: left, y: 0, toJSON: () => ({}) };
}

beforeEach(() => {
  resetPaneLayoutForTest();
  installCompanionPanes();
  // The app installs the terminal drawer's toggle at startup.
  setStepBackTerminalToggle(runTerminalToggle);
  setCompactLayoutForTest(true);
  showCompactThread();
});

afterEach(() => {
  lockState.locked = false;
  document.body.innerHTML = '';
  setCompactLayoutForTest(false);
  showCompactList();
  resetPaneLayoutForTest();
});

describe('answerBackPress', () => {
  it('lets an open surface consume the press first, and changes nothing else', () => {
    const consume = (event: Event) => event.preventDefault();
    window.addEventListener('keydown', consume);
    try {
      expect(answerBackPress()).toBe(true);
      expect(getCompactScreen()).toBe('thread');
    } finally {
      window.removeEventListener('keydown', consume);
    }
  });

  it('closes a terminal drawer stacked over the chat before anything moves', () => {
    setPaneLayoutItemsForTest([threadItem('main')]);
    const pane = createPane('main');
    focusPane('main');
    pane.setShowTerminal(true);

    expect(answerBackPress()).toBe(true);
    expect(pane.showTerminal).toBe(false);
    expect(getCompactScreen()).toBe('thread');
  });

  it('sends a focused terminal\'s Escape to the pane, never into xterm', () => {
    setPaneLayoutItemsForTest([threadItem('main')]);
    createPane('main');
    mountStrip([{ paneId: 'main', kind: 'thread', onScreen: true }]);
    const section = document.querySelector<HTMLElement>('[data-pane-id="main"]')!;
    const xterm = document.createElement('div');
    xterm.className = 'xterm';
    const textarea = document.createElement('textarea');
    xterm.appendChild(textarea);
    section.appendChild(xterm);
    textarea.focus();
    let reachedXterm = false;
    textarea.addEventListener('keydown', () => {
      reachedXterm = true;
    });
    let sawAtPane: EventTarget | null = null;
    section.addEventListener('keydown', (event) => {
      sawAtPane = event.target;
    });

    answerBackPress();
    expect(reachedXterm).toBe(false);
    expect(sawAtPane).toBe(section);
  });

  it('closes the companion on screen and brings its thread back', () => {
    setPaneLayoutItemsForTest([threadItem('main')]);
    createPane('main');
    const review = openCompanion('main', 'review')!;
    mountStrip([
      { paneId: 'main', kind: 'thread', onScreen: false },
      { paneId: review.paneId, kind: 'review', onScreen: true },
    ]);
    const revealed: string[] = [];
    window.addEventListener(REVEAL_PANE_EVENT, ((event: CustomEvent<{ paneId: string }>) => {
      revealed.push(event.detail.paneId);
    }) as EventListener);

    expect(answerBackPress()).toBe(true);
    expect(isCompanionOpen('main', 'review')).toBe(false);
    expect(revealed).toEqual(['main']);
    expect(getCompactScreen()).toBe('thread');
  });

  it('steps out of a view open inside the companion on screen before closing it', () => {
    setPaneLayoutItemsForTest([threadItem('main')]);
    createPane('main');
    const review = openCompanion('main', 'review')!;
    mountStrip([
      { paneId: 'main', kind: 'thread', onScreen: false },
      { paneId: review.paneId, kind: 'review', onScreen: true },
    ]);
    let logOpen = true;
    const dispose = registerPaneBackStep(review.paneId, () => {
      if (!logOpen) return false;
      logOpen = false;
      return true;
    });
    try {
      expect(answerBackPress()).toBe(true);
      expect(logOpen).toBe(false);
      expect(isCompanionOpen('main', 'review')).toBe(true);
      expect(answerBackPress()).toBe(true);
      expect(isCompanionOpen('main', 'review')).toBe(false);
    } finally {
      dispose();
    }
  });

  it('closes the companion on screen before a terminal the source thread still holds', () => {
    setPaneLayoutItemsForTest([threadItem('main')]);
    const pane = createPane('main');
    focusPane('main');
    pane.setShowTerminal(true);
    // Opening a companion leaves focus on the source, so the focused pane
    // is the one with the terminal while the review pane is what is seen.
    const review = openCompanion('main', 'review')!;
    mountStrip([
      { paneId: 'main', kind: 'thread', onScreen: false },
      { paneId: review.paneId, kind: 'review', onScreen: true },
    ]);
    const revealed: string[] = [];
    window.addEventListener(REVEAL_PANE_EVENT, ((event: CustomEvent<{ paneId: string }>) => {
      revealed.push(event.detail.paneId);
    }) as EventListener);

    expect(answerBackPress()).toBe(true);
    expect(isCompanionOpen('main', 'review')).toBe(false);
    expect(pane.showTerminal).toBe(true);
    expect(revealed).toEqual(['main']);

    // With the thread back on screen the next press takes the terminal.
    document.body.innerHTML = '';
    mountStrip([{ paneId: 'main', kind: 'thread', onScreen: true }]);
    expect(answerBackPress()).toBe(true);
    expect(pane.showTerminal).toBe(false);
    expect(getCompactScreen()).toBe('thread');
  });

  it('absorbs every press while the app lock is up, and moves nothing', () => {
    setPaneLayoutItemsForTest([threadItem('main')]);
    createPane('main');
    mountStrip([{ paneId: 'main', kind: 'thread', onScreen: true }]);
    lockState.locked = true;

    expect(answerBackPress()).toBe(true);
    expect(getCompactScreen()).toBe('thread');

    // The root too: a locked list screen must not exit the app either.
    showCompactList();
    expect(answerBackPress()).toBe(true);
    expect(getCompactScreen()).toBe('list');

    // The bare ladder is what a browser's Back runs, and it has no lock.
    lockState.locked = false;
    showCompactThread();
    expect(stepBack()).toBe(true);
    expect(getCompactScreen()).toBe('list');
  });

  it('goes from a thread with nothing stacked on it to the list', () => {
    setPaneLayoutItemsForTest([threadItem('main')]);
    createPane('main');
    mountStrip([{ paneId: 'main', kind: 'thread', onScreen: true }]);

    expect(answerBackPress()).toBe(true);
    expect(getCompactScreen()).toBe('list');
  });

  it('answers false from the list, which is the root, and off compact', () => {
    showCompactList();
    expect(answerBackPress()).toBe(false);

    setCompactLayoutForTest(false);
    showCompactThread();
    expect(answerBackPress()).toBe(false);
  });
});
