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
  dispose: ReturnType<typeof vi.fn>;
} {
  let hasWebgl = initialWebgl;
  const dispose = vi.fn();
  const built = {
    get hasWebgl() {
      return hasWebgl;
    },
    dispose,
  } as unknown as BuiltTerminal;
  return {
    built,
    setHasWebgl: (value: boolean) => {
      hasWebgl = value;
    },
    dispose,
  };
}

describe('terminalWarmPool', () => {
  it('releases a parked terminal\'s idle-eviction timer when it is taken back or evicted', () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      const handle = {};
      const taken = fakeBuilt(true);
      parkWarmTerminal({ terminalID: 'term-take', handle, paneId: 'main', backend: 'home', built: taken.built });
      expect(vi.getTimerCount()).toBe(1);
      expect(takeWarmTerminal(handle, 'term-take')).toBe(taken.built);
      expect(vi.getTimerCount()).toBe(0);

      const lost = fakeBuilt(true);
      parkWarmTerminal({ terminalID: 'term-lost', handle, paneId: 'main', backend: 'home', built: lost.built });
      lost.setHasWebgl(false);
      expect(takeWarmTerminal(handle, 'term-lost')).toBeNull();
      expect(lost.dispose).toHaveBeenCalledOnce();
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it('discards and disposes a parked terminal whose WebGL2 context was lost while parked', () => {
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

  it('an idle trim keeps the most recently parked terminal, and a hidden trim disposes every one', () => {
    const handle = {};
    const older = fakeBuilt(true);
    const newer = fakeBuilt(true);
    parkWarmTerminal({ terminalID: 'term-older', handle, paneId: 'main', backend: 'home', built: older.built });
    parkWarmTerminal({ terminalID: 'term-newer', handle, paneId: 'main', backend: 'home', built: newer.built });

    trimColdCaches('idle');
    expect(older.dispose).toHaveBeenCalledOnce();
    expect(newer.dispose).not.toHaveBeenCalled();
    expect(takeWarmTerminal(handle, 'term-older')).toBeNull();
    expect(takeWarmTerminal(handle, 'term-newer')).toBe(newer.built);

    parkWarmTerminal({ terminalID: 'term-newer', handle, paneId: 'main', backend: 'home', built: newer.built });
    trimColdCaches('hidden');
    expect(newer.dispose).toHaveBeenCalledOnce();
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
