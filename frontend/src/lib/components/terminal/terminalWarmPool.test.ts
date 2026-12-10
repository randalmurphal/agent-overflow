import { describe, expect, it, vi } from 'vitest';
import type { BuiltTerminal } from './terminalXterm';
import { parkWarmTerminal, takeWarmTerminal } from './terminalWarmPool';
import { removePaneLayoutItem, setPaneLayoutItems } from '../../stores/paneLayout.svelte';
import { trimColdCaches } from '../../stores/idleCacheTrim';
import { getThreadTerminalState, releaseThreadTerminalState } from '../../stores/terminalStore.svelte';
import { reconcileTerminalSurfaces, resyncTerminalOutputs } from '../../stores/eventsTerminal';

function fakeBuilt(initialWebgl = true): {
  built: BuiltTerminal;
  setHasWebgl: (value: boolean) => void;
  setCanRestoreWebgl: (value: boolean) => void;
  releaseWebgl: ReturnType<typeof vi.fn>;
  restoreWebgl: ReturnType<typeof vi.fn>;
  dispose: ReturnType<typeof vi.fn>;
} {
  let hasWebgl = initialWebgl;
  let canRestoreWebgl = initialWebgl;
  const releaseWebgl = vi.fn(() => {
    hasWebgl = false;
  });
  const restoreWebgl = vi.fn(() => {
    if (!canRestoreWebgl) return false;
    hasWebgl = true;
    return true;
  });
  const dispose = vi.fn(() => {
    hasWebgl = false;
    canRestoreWebgl = false;
  });
  const built = {
    get hasWebgl() {
      return hasWebgl;
    },
    get canRestoreWebgl() {
      return canRestoreWebgl;
    },
    releaseWebgl,
    restoreWebgl,
    dispose,
  } as unknown as BuiltTerminal;
  return {
    built,
    setHasWebgl: (value: boolean) => {
      hasWebgl = value;
      if (!value) canRestoreWebgl = false;
    },
    setCanRestoreWebgl: (value: boolean) => {
      canRestoreWebgl = value;
    },
    releaseWebgl,
    restoreWebgl,
    dispose,
  };
}

describe('terminalWarmPool', () => {
  it('releases WebGL immediately on park and clears its idle-eviction timer when taken back or evicted', () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      const handle = {};
      const taken = fakeBuilt(true);
      parkWarmTerminal({ terminalID: 'term-take', handle, paneId: 'main', backend: 'home', built: taken.built });
      expect(taken.releaseWebgl).toHaveBeenCalledOnce();
      expect(taken.built.hasWebgl).toBe(false);
      expect(taken.built.canRestoreWebgl).toBe(true);
      expect(vi.getTimerCount()).toBe(1);
      expect(takeWarmTerminal(handle, 'term-take')).toBe(taken.built);
      expect(vi.getTimerCount()).toBe(0);

      const lost = fakeBuilt(true);
      parkWarmTerminal({ terminalID: 'term-lost', handle, paneId: 'main', backend: 'home', built: lost.built });
      lost.setCanRestoreWebgl(false);
      expect(takeWarmTerminal(handle, 'term-lost')).toBeNull();
      expect(lost.dispose).toHaveBeenCalledOnce();
      expect(vi.getTimerCount()).toBe(0);

      // Parked xterm keeps scrollback across a 60s collapse and evicts at 120s.
      const aged = fakeBuilt(true);
      parkWarmTerminal({ terminalID: 'term-aged', handle, paneId: 'main', backend: 'home', built: aged.built });
      vi.advanceTimersByTime(60_000);
      expect(aged.dispose).not.toHaveBeenCalled();
      vi.advanceTimersByTime(60_000);
      expect(aged.dispose).toHaveBeenCalledOnce();
      expect(takeWarmTerminal(handle, 'term-aged')).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('discards and disposes a parked terminal whose WebGL2 context cannot be restored', () => {
    const handle = {};
    const entry = fakeBuilt(true);
    parkWarmTerminal({
      terminalID: 'term-1',
      handle,
      paneId: 'main',
      backend: 'home',
      built: entry.built,
    });

    entry.setHasWebgl(false);

    expect(takeWarmTerminal(handle, 'term-1')).toBeNull();
    expect(entry.dispose).toHaveBeenCalledOnce();
  });

  it.each([
    ['a terminal:output gap', resyncTerminalOutputs],
    ['a reconnect', reconcileTerminalSurfaces],
  ])('evicts only the warm terminals of the backend %s names', (_, recover) => {
    const handleHome = {};
    const handleRemote = {};
    const homeEntry = fakeBuilt(true);
    const remoteEntry = fakeBuilt(true);

    parkWarmTerminal({
      terminalID: 'term-home',
      handle: handleHome,
      paneId: 'main',
      backend: 'home',
      built: homeEntry.built,
    });
    parkWarmTerminal({
      terminalID: 'term-remote',
      handle: handleRemote,
      paneId: 'pane-2',
      backend: 'peer-1',
      built: remoteEntry.built,
    });

    recover('peer-1');

    expect(remoteEntry.dispose).toHaveBeenCalledOnce();
    expect(homeEntry.dispose).not.toHaveBeenCalled();
    expect(takeWarmTerminal(handleRemote, 'term-remote')).toBeNull();
    expect(takeWarmTerminal(handleHome, 'term-home')).toBe(homeEntry.built);
  });

  it('disposes instead of parking when the owning pane was removed in the same flush', async () => {
    setPaneLayoutItems([{ id: 'pane-closing', paneId: 'pane-closing', kind: 'thread', widthPx: 500 }]);
    const handle = {};
    const entry = fakeBuilt(true);

    // Mirrors destroyPane: layout removal fires synchronously BEFORE Svelte's
    // unmount microtask calls TerminalBody.onDestroy -> parkWarmTerminal.
    removePaneLayoutItem('pane-closing');
    parkWarmTerminal({
      terminalID: 'term-closing',
      handle,
      paneId: 'pane-closing',
      backend: 'home',
      built: entry.built,
    });

    expect(entry.dispose).toHaveBeenCalledOnce();
    expect(takeWarmTerminal(handle, 'term-closing')).toBeNull();
    await Promise.resolve();
    await Promise.resolve();
  });

  it('marks thread terminal handles released on releaseThreadTerminalState', () => {
    const handle = getThreadTerminalState('thread-del');
    expect(handle.isReleased()).toBe(false);
    releaseThreadTerminalState('thread-del');
    expect(handle.isReleased()).toBe(true);
  });

  it.each(['idle', 'busy', 'hidden'] as const)('a %s trim disposes every parked terminal', (mode) => {
    const handle = {};
    const older = fakeBuilt(true);
    const newer = fakeBuilt(true);
    parkWarmTerminal({ terminalID: 'term-older', handle, paneId: 'main', backend: 'home', built: older.built });
    parkWarmTerminal({ terminalID: 'term-newer', handle, paneId: 'main', backend: 'home', built: newer.built });

    trimColdCaches(mode);
    expect(older.dispose).toHaveBeenCalledOnce();
    expect(newer.dispose).toHaveBeenCalledOnce();
    expect(takeWarmTerminal(handle, 'term-older')).toBeNull();
    expect(takeWarmTerminal(handle, 'term-newer')).toBeNull();
  });

  it('parks at most two terminals, disposing the least recently parked', () => {
    const handle = {};
    const entries = [fakeBuilt(true), fakeBuilt(true), fakeBuilt(true)];
    entries.forEach((entry, index) => {
      parkWarmTerminal({ terminalID: `term-${index}`, handle, paneId: 'main', backend: 'home', built: entry.built });
    });
    expect(entries[0].dispose).toHaveBeenCalledOnce();
    expect(entries[1].dispose).not.toHaveBeenCalled();
    expect(takeWarmTerminal(handle, 'term-1')).toBe(entries[1].built);
    expect(takeWarmTerminal(handle, 'term-2')).toBe(entries[2].built);
  });
});
