import {
  afterEach,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from 'vitest';
import {
  areGroupJumpTargetsRendered,
  cycleGroupJumpMode,
  enterGroupThreadsJump,
  getJumpHintsVisible,
  getJumpMode,
  getRailJumpHintsVisible,
  isJumpModifierHeld,
  jumpLabelForGroup,
  jumpLabelForThread,
  setGroupJumpSnapshotReader,
  setKeyboardModifierPlatformForTest,
  subscribeJumpHints,
  syncGroupJumpHints,
  trackSidebarJumpRows,
  type JumpGroupSnapshot,
} from './keyboardModifiers.svelte';
import { getSidebarJumpThreadIds } from './sidebarThreadOrder';

function dispatchModKeyDown(target?: HTMLElement, key: 'Control' | 'Meta' = 'Control'): void {
  const event = new KeyboardEvent('keydown', { key, bubbles: true });
  if (target) {
    Object.defineProperty(event, 'target', { value: target });
  }
  window.dispatchEvent(event);
}

function dispatchModKeyUp(key: 'Control' | 'Meta' = 'Control'): void {
  window.dispatchEvent(new KeyboardEvent('keyup', { key, bubbles: true }));
}

function dispatchBlur(): void {
  window.dispatchEvent(new Event('blur'));
}

function makeRow(threadId: string, eligible = true): HTMLElement {
  const div = document.createElement('div');
  div.dataset.sidebarThreadId = threadId;
  div.setAttribute('data-sidebar-thread-id', threadId);
  if (eligible) div.setAttribute('data-sidebar-jump-target', '');
  document.body.appendChild(div);
  return div;
}

function makeGroupRow(groupId: string): HTMLElement {
  const div = document.createElement('div');
  div.dataset.sidebarGroupId = groupId;
  div.setAttribute('data-sidebar-group-id', groupId);
  document.body.appendChild(div);
  return div;
}

describe('keyboardModifiers store', () => {
  let bodyTracking: { destroy: () => void };
  beforeEach(() => {
    vi.useFakeTimers();
    document.body.innerHTML = '';
    bodyTracking = trackSidebarJumpRows(document.body);
  });

  afterEach(() => {
    vi.useRealTimers();
    document.body.innerHTML = '';
  });

  describe('hint visibility timing', () => {
    it('shows hints after the 100ms delay', () => {
      const release = subscribeJumpHints();
      makeRow('t1');
      dispatchModKeyDown();
      expect(getJumpHintsVisible()).toBe(false);
      vi.advanceTimersByTime(99);
      expect(getJumpHintsVisible()).toBe(false);
      vi.advanceTimersByTime(2);
      expect(getJumpHintsVisible()).toBe(true);
      release();
    });

    it('cancels the timer if keyup arrives before the delay elapses', () => {
      const release = subscribeJumpHints();
      makeRow('t1');
      dispatchModKeyDown();
      vi.advanceTimersByTime(50);
      dispatchModKeyUp();
      vi.advanceTimersByTime(200);
      expect(getJumpHintsVisible()).toBe(false);
      release();
    });

    it('clears visibility and the label map on keyup after a successful show', () => {
      const release = subscribeJumpHints();
      makeRow('t1');
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);
      expect(getJumpHintsVisible()).toBe(true);
      expect(jumpLabelForThread('t1')).toBe('1');
      dispatchModKeyUp();
      expect(getJumpHintsVisible()).toBe(false);
      expect(jumpLabelForThread('t1')).toBeUndefined();
      release();
    });

    it('clears visibility on window blur (cmd-tab)', () => {
      const release = subscribeJumpHints();
      makeRow('t1');
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);
      expect(getJumpHintsVisible()).toBe(true);
      dispatchBlur();
      expect(getJumpHintsVisible()).toBe(false);
      release();
    });

    // null leaves the platform to detection, which is not macOS here.
    it.each([
      ['Meta on non-macOS hosts', 'Meta', null],
      ['Control on macOS hosts', 'Control', true],
    ] as const)('ignores %s', (_name, key, isMac) => {
      setKeyboardModifierPlatformForTest(isMac);
      const release = subscribeJumpHints();
      makeRow('t1');
      dispatchModKeyDown(undefined, key);
      vi.advanceTimersByTime(200);
      expect(getJumpHintsVisible()).toBe(false);
      release();
    });
  });

  describe('editable-target behavior', () => {
    it.each([
      ['an input', 'input'],
      ['a textarea', 'textarea'],
    ] as const)('shows hints when the modifier hold starts inside %s', (_name, tag) => {
      const release = subscribeJumpHints();
      const field = document.createElement(tag);
      document.body.appendChild(field);
      makeRow('t1');
      dispatchModKeyDown(field);
      vi.advanceTimersByTime(200);
      expect(getJumpHintsVisible()).toBe(true);
      release();
    });
  });

  describe('jump label map', () => {
    it('assigns labels 1..N for the first 9 eligible rows in DOM order', () => {
      const release = subscribeJumpHints();
      for (let i = 1; i <= 12; i += 1) makeRow(`t${i}`);
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);
      expect(jumpLabelForThread('t1')).toBe('1');
      expect(jumpLabelForThread('t9')).toBe('9');
      // Beyond the cap, no label.
      expect(jumpLabelForThread('t10')).toBeUndefined();
      release();
    });

    it('skips rows without a front-burner pin target', () => {
      const release = subscribeJumpHints();
      makeRow('unpinned', false);
      makeRow('front');
      makeRow('back', false);
      makeRow('next-front');
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);
      expect(jumpLabelForThread('unpinned')).toBeUndefined();
      expect(jumpLabelForThread('back')).toBeUndefined();
      expect(jumpLabelForThread('front')).toBe('1');
      expect(jumpLabelForThread('next-front')).toBe('2');
      release();
    });

    it('keeps hints aligned with jumps across reorder, pin changes, and removal during a hold', async () => {
      const release = subscribeJumpHints();
      const first = makeRow('first');
      const second = makeRow('second');
      const third = makeRow('third', false);
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);

      const expectAligned = (ids: string[]) => {
        expect(getSidebarJumpThreadIds()).toEqual(ids);
        for (const [index, id] of ids.entries()) {
          expect(jumpLabelForThread(id)).toBe(String(index + 1));
        }
      };
      document.body.prepend(second);
      await vi.advanceTimersByTimeAsync(0);
      expectAligned(['second', 'first']);

      first.removeAttribute('data-sidebar-jump-target');
      third.setAttribute('data-sidebar-jump-target', '');
      await vi.advanceTimersByTimeAsync(0);
      expectAligned(['second', 'third']);
      expect(jumpLabelForThread('first')).toBeUndefined();

      second.remove();
      await vi.advanceTimersByTimeAsync(0);
      expectAligned(['third']);
      expect(jumpLabelForThread('second')).toBeUndefined();

      third.remove();
      await vi.advanceTimersByTimeAsync(0);
      expectAligned([]);
      expect(jumpLabelForThread('third')).toBeUndefined();
      release();
    });

    it('clears hints on sidebar removal and observes its replacement during the same hold', async () => {
      bodyTracking.destroy();
      const release = subscribeJumpHints();
      const root = document.createElement('aside');
      document.body.append(root);
      const tracking = trackSidebarJumpRows(root);
      root.append(makeRow('first'));
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);
      expect(jumpLabelForThread('first')).toBe('1');

      tracking.destroy();
      root.remove();
      await vi.advanceTimersByTimeAsync(0);
      expect(jumpLabelForThread('first')).toBeUndefined();

      const replacement = document.createElement('aside');
      document.body.append(replacement);
      replacement.append(makeRow('second'));
      const nextTracking = trackSidebarJumpRows(replacement);
      expect(jumpLabelForThread('second')).toBe('1');
      replacement.append(makeRow('third'));
      await vi.advanceTimersByTimeAsync(0);
      expect(jumpLabelForThread('third')).toBe('2');
      release();
      nextTracking.destroy();
    });

    it('does not rescan for status, title, or hint content changes', async () => {
      const release = subscribeJumpHints();
      const row = makeRow('first');
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);
      const query = vi.spyOn(document, 'querySelectorAll');
      try {
        row.dataset.liveStatus = 'running';
        row.className = 'active';
        const title = document.createElement('span');
        row.append(title);
        title.textContent = 'A new title';
        await vi.advanceTimersByTimeAsync(0);
        expect(query).not.toHaveBeenCalled();
        expect(jumpLabelForThread('first')).toBe('1');
      } finally {
        query.mockRestore();
        release();
      }
    });

    it('returns an empty map when no rows are present', () => {
      const release = subscribeJumpHints();
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);
      expect(jumpLabelForThread('any')).toBeUndefined();
      release();
    });
  });

  describe('refcount lifecycle', () => {
    it('keeps listeners installed while at least one subscriber is active', () => {
      const releaseA = subscribeJumpHints();
      const releaseB = subscribeJumpHints();
      releaseA();
      releaseA();
      makeRow('t1');
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);
      // B is still subscribed → listener still installed → keydown handled.
      expect(getJumpHintsVisible()).toBe(true);
      releaseB();
    });

    it('tears down listeners after the last subscriber leaves', () => {
      const release = subscribeJumpHints();
      release();
      // No subscribers left — keydown should be ignored.
      makeRow('t1');
      dispatchModKeyDown();
      vi.advanceTimersByTime(200);
      expect(getJumpHintsVisible()).toBe(false);
    });

    it('clears labels and stops observing after release, blur, and teardown', async () => {
      for (const end of ['keyup', 'blur', 'release']) {
        const release = subscribeJumpHints();
        const row = makeRow('first');
        dispatchModKeyDown();
        vi.advanceTimersByTime(101);
        expect(jumpLabelForThread('first')).toBe('1');
        if (end === 'keyup') dispatchModKeyUp();
        else if (end === 'blur') dispatchBlur();
        else release();
        row.dataset.sidebarThreadId = 'changed';
        await vi.advanceTimersByTimeAsync(0);
        expect(getJumpHintsVisible()).toBe(false);
        expect(jumpLabelForThread('first')).toBeUndefined();
        expect(jumpLabelForThread('changed')).toBeUndefined();
        release();
        row.remove();
      }
    });
  });

  describe('group-jump mode (Hold Mod + G)', () => {
    const groupA = {
      id: 'g-a',
      threads: [{ id: 'ga-1' }, { id: 'ga-2' }],
    };
    const groupB = {
      id: 'g-b',
      threads: [{ id: 'gb-1' }, { id: 'gb-2' }],
    };

    it('cycles pins -> group-threads -> groups -> pins from a grouped thread and cancels early delay', () => {
      const release = subscribeJumpHints();
      const releaseReader = setGroupJumpSnapshotReader((): JumpGroupSnapshot => ({
        visibleGroups: [groupA, groupB],
        focusedGroup: groupA,
      }));
      makeRow('pin-1');
      makeGroupRow('g-a');
      makeRow('ga-1', false);
      makeRow('ga-2', false);
      makeGroupRow('g-b');

      // Tap G before the 100ms delay elapses: hints appear immediately and
      // the pending timer must not clobber group mode when it would have fired.
      dispatchModKeyDown();
      expect(isJumpModifierHeld()).toBe(true);
      expect(getJumpHintsVisible()).toBe(false);
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpHintsVisible()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-a' });
      expect(jumpLabelForThread('ga-1')).toBe('1');
      expect(jumpLabelForThread('ga-2')).toBe('2');
      expect(jumpLabelForThread('pin-1')).toBeUndefined();
      expect(areGroupJumpTargetsRendered()).toBe(true);

      vi.advanceTimersByTime(150);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-a' });

      // Second G flips to all visible groups.
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'groups' });
      expect(jumpLabelForThread('ga-1')).toBeUndefined();
      expect(jumpLabelForGroup('g-a')).toBe('1');
      expect(jumpLabelForGroup('g-b')).toBe('2');
      expect(areGroupJumpTargetsRendered()).toBe(true);

      // Third G cycles back to top-level front-burner pins while Mod stays held.
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'pins' });
      expect(jumpLabelForGroup('g-a')).toBeUndefined();
      expect(jumpLabelForThread('pin-1')).toBe('1');

      dispatchModKeyUp();
      expect(isJumpModifierHeld()).toBe(false);
      expect(getJumpHintsVisible()).toBe(false);
      expect(getJumpMode()).toEqual({ kind: 'pins' });
      releaseReader();
      release();
    });

    it('refuses cycleGroupJumpMode when Mod is not held (palette / non-Mod invocation)', () => {
      const release = subscribeJumpHints();
      const releaseReader = setGroupJumpSnapshotReader((): JumpGroupSnapshot => ({
        visibleGroups: [groupA, groupB],
        focusedGroup: groupA,
      }));

      expect(isJumpModifierHeld()).toBe(false);
      expect(cycleGroupJumpMode()).toBe(false);
      expect(getJumpHintsVisible()).toBe(false);
      expect(getJumpMode()).toEqual({ kind: 'pins' });

      releaseReader();
      release();
    });

    it('skips the groups list step when only one visible group exists', () => {
      const release = subscribeJumpHints();
      const releaseReader = setGroupJumpSnapshotReader((): JumpGroupSnapshot => ({
        visibleGroups: [groupA],
        focusedGroup: groupA,
      }));
      makeRow('pin-1');

      dispatchModKeyDown();
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-a' });
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'pins' });
      expect(jumpLabelForThread('pin-1')).toBe('1');

      dispatchModKeyUp();
      releaseReader();
      release();
    });

    it('starts in groups mode from an ungrouped thread and flips into group-threads on enterGroupThreadsJump', () => {
      const release = subscribeJumpHints();
      const snap: JumpGroupSnapshot = {
        visibleGroups: [groupA, groupB],
        focusedGroup: null,
      };
      const releaseReader = setGroupJumpSnapshotReader(() => snap);

      dispatchModKeyDown();
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'groups' });
      expect(jumpLabelForGroup('g-a')).toBe('1');
      expect(jumpLabelForGroup('g-b')).toBe('2');

      enterGroupThreadsJump('g-b', snap);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-b' });
      expect(jumpLabelForGroup('g-b')).toBeUndefined();
      expect(jumpLabelForThread('gb-1')).toBe('1');
      expect(jumpLabelForThread('gb-2')).toBe('2');

      dispatchModKeyUp();
      expect(getJumpMode()).toEqual({ kind: 'pins' });
      expect(jumpLabelForThread('gb-1')).toBeUndefined();
      releaseReader();
      release();
    });

    it('is a clean no-op when no jumpable groups exist', () => {
      const release = subscribeJumpHints();
      const releaseReader = setGroupJumpSnapshotReader((): JumpGroupSnapshot => ({
        visibleGroups: [],
        focusedGroup: null,
      }));
      makeRow('pin-1');

      dispatchModKeyDown();
      expect(cycleGroupJumpMode()).toBe(false);
      expect(getJumpHintsVisible()).toBe(false);
      expect(getJumpMode()).toEqual({ kind: 'pins' });

      dispatchModKeyUp();
      releaseReader();
      release();
    });

    it('falls back to pins when the active group is deleted or emptied mid-hold', () => {
      const release = subscribeJumpHints();
      let currentSnap: JumpGroupSnapshot = { visibleGroups: [groupA], focusedGroup: groupA };
      const releaseReader = setGroupJumpSnapshotReader(() => currentSnap);
      makeRow('pin-1');

      dispatchModKeyDown();
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-a' });
      expect(jumpLabelForThread('pin-1')).toBeUndefined();

      currentSnap = { visibleGroups: [], focusedGroup: null };
      syncGroupJumpHints(currentSnap);
      expect(getJumpMode()).toEqual({ kind: 'pins' });
      expect(jumpLabelForThread('pin-1')).toBe('1');

      dispatchModKeyUp();
      releaseReader();
      release();
    });

    it('reports areGroupJumpTargetsRendered false when members are hidden or sidebar is unmounted', () => {
      const release = subscribeJumpHints();
      const releaseReader = setGroupJumpSnapshotReader((): JumpGroupSnapshot => ({
        visibleGroups: [groupA],
        focusedGroup: groupA,
      }));
      // Only ga-1 is rendered (e.g. collapsed group preview); ga-2 is hidden.
      makeGroupRow('g-a');
      makeRow('ga-1', false);

      dispatchModKeyDown();
      expect(cycleGroupJumpMode()).toBe(true);
      expect(areGroupJumpTargetsRendered()).toBe(false);

      // Render ga-2 and verify full coverage.
      makeRow('ga-2', false);
      expect(cycleGroupJumpMode()).toBe(true); // -> pins
      expect(cycleGroupJumpMode()).toBe(true); // -> group-threads
      expect(areGroupJumpTargetsRendered()).toBe(true);

      // Unmount tracked sidebar root (collapsed sidebar) -> not rendered.
      bodyTracking.destroy();
      expect(areGroupJumpTargetsRendered()).toBe(false);

      dispatchModKeyUp();
      releaseReader();
      release();
    });

    it('Escape dismisses group-jump mode with preventDefault and stopPropagation, leaving plain pin-hold untouched', () => {
      const release = subscribeJumpHints();
      const releaseReader = setGroupJumpSnapshotReader((): JumpGroupSnapshot => ({
        visibleGroups: [groupA],
        focusedGroup: groupA,
      }));
      makeRow('pin-1');

      // Plain pin hold: Esc does not interfere.
      dispatchModKeyDown();
      vi.advanceTimersByTime(101);
      expect(getJumpHintsVisible()).toBe(true);
      const plainEsc = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
      window.dispatchEvent(plainEsc);
      expect(getJumpHintsVisible()).toBe(true);
      expect(plainEsc.defaultPrevented).toBe(false);
      dispatchModKeyUp();

      // Active group-jump mode: Esc cancels mode, prevents default, and stops
      // propagation before element-level Esc handlers can also fire.
      const child = document.createElement('div');
      document.body.appendChild(child);
      const childEsc = vi.fn();
      child.addEventListener('keydown', childEsc);

      dispatchModKeyDown();
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-a' });
      const groupEsc = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
      child.dispatchEvent(groupEsc);
      expect(getJumpHintsVisible()).toBe(false);
      expect(getJumpMode()).toEqual({ kind: 'pins' });
      expect(groupEsc.defaultPrevented).toBe(true);
      expect(childEsc).not.toHaveBeenCalled();

      child.remove();
      releaseReader();
      release();
    });

    it('resets group-jump mode on blur and on unmodified keydown if modifier keyup was missed', () => {
      const release = subscribeJumpHints();
      const releaseReader = setGroupJumpSnapshotReader((): JumpGroupSnapshot => ({
        visibleGroups: [groupA],
        focusedGroup: groupA,
      }));

      // Window blur resets group mode.
      dispatchModKeyDown();
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-a' });
      dispatchBlur();
      expect(getJumpHintsVisible()).toBe(false);
      expect(getJumpMode()).toEqual({ kind: 'pins' });

      // Regular key without ctrlKey/metaKey resets cleanly.
      dispatchModKeyDown();
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-a' });
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'a', bubbles: true }));
      expect(getJumpHintsVisible()).toBe(false);
      expect(getJumpMode()).toEqual({ kind: 'pins' });

      releaseReader();
      release();
    });

    it('ignores auto-repeated G keydowns so holding Mod+G does not flicker modes', () => {
      const release = subscribeJumpHints();
      const releaseReader = setGroupJumpSnapshotReader((): JumpGroupSnapshot => ({
        visibleGroups: [groupA, groupB],
        focusedGroup: groupA,
      }));

      dispatchModKeyDown();
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'g', ctrlKey: true, repeat: false, bubbles: true }));
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-a' });

      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'g', ctrlKey: true, repeat: true, bubbles: true }));
      expect(cycleGroupJumpMode()).toBe(false);
      expect(getJumpMode()).toEqual({ kind: 'group-threads', groupId: 'g-a' });

      // Fresh tap (repeat: false) resumes cycling.
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'g', ctrlKey: true, repeat: false, bubbles: true }));
      expect(cycleGroupJumpMode()).toBe(true);
      expect(getJumpMode()).toEqual({ kind: 'groups' });

      dispatchModKeyUp();
      releaseReader();
      release();
    });
  });

  describe('Alt/Option rail jump hints', () => {
    it('reveals rail jump hints after a 220ms deliberate Option/Alt hold and clears on keyup or blur', () => {
      const release = subscribeJumpHints();
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Alt', altKey: true, bubbles: true }));
      expect(getRailJumpHintsVisible()).toBe(false);
      vi.advanceTimersByTime(219);
      expect(getRailJumpHintsVisible()).toBe(false);
      vi.advanceTimersByTime(2);
      expect(getRailJumpHintsVisible()).toBe(true);

      // Pressing Alt+1 while hints are already visible keeps them up while Alt stays held.
      window.dispatchEvent(new KeyboardEvent('keydown', { key: '¡', code: 'Digit1', altKey: true, bubbles: true }));
      expect(getRailJumpHintsVisible()).toBe(true);

      window.dispatchEvent(new KeyboardEvent('keyup', { key: 'Alt', bubbles: true }));
      expect(getRailJumpHintsVisible()).toBe(false);

      // Blur mid-hold also clears.
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Alt', altKey: true, bubbles: true }));
      vi.advanceTimersByTime(250);
      expect(getRailJumpHintsVisible()).toBe(true);
      dispatchBlur();
      expect(getRailJumpHintsVisible()).toBe(false);
      release();
    });

    it('cancels the reveal when a quick Option chord (word edit) fires before the hold delay', () => {
      const release = subscribeJumpHints();
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Alt', altKey: true, bubbles: true }));
      vi.advanceTimersByTime(60);
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Backspace', altKey: true, bubbles: true }));
      vi.advanceTimersByTime(300);
      expect(getRailJumpHintsVisible()).toBe(false);

      // After releasing Alt, a fresh deliberate hold reveals again.
      window.dispatchEvent(new KeyboardEvent('keyup', { key: 'Alt', bubbles: true }));
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Alt', altKey: true, bubbles: true }));
      vi.advanceTimersByTime(230);
      expect(getRailJumpHintsVisible()).toBe(true);

      // Missed keyup safety net: an unmodified keydown clears visibility.
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'a', altKey: false, bubbles: true }));
      expect(getRailJumpHintsVisible()).toBe(false);
      release();
    });
  });
});
