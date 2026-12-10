// Bounded LRU pool of detached live xterm instances so toggling the terminal
// drawer or switching terminal tabs reattaches the existing terminal buffer
// and scrollback without an RPC replay round-trip.
//
// While parked, the WebGL2 renderer + glyph atlas + GPU context are released
// immediately (`releaseWebgl()`) so collapsed drawers and background tabs hold
// zero WebGL2 contexts or Metal/IOSurface backing stores; `TerminalBody`
// restores WebGL2 on warm reattach.
//
// Instances are evicted immediately when their tab exits, their pane leaves
// the layout, their pending output overflows while parked, the LRU cap is
// reached, they sit unused past the idle window, or any idle/hidden cache trim
// runs (the backend PTY and its 256 KiB replay ring stay alive independently).

import { registerIdleCacheTrimmer } from '../../stores/idleCacheTrim';
import { onPaneLayoutItemsRemoved } from '../../stores/paneLayout.svelte';
import { setWarmTerminalEvictor } from '../../stores/terminalStore.svelte';
import type { BackendKey } from '../../transport/backendKey';
import { createLifetime, type Lifetime } from '../../utils/lifetime';
import { createStore } from '../../utils/store.svelte';
import type { BuiltTerminal } from './terminalXterm';

export interface WarmTerminalEntry {
  terminalID: string;
  handle: object;
  paneId: string;
  backend: BackendKey;
  built: BuiltTerminal;
}

interface StoredWarmTerminal extends WarmTerminalEntry {
  /** Owns the idle-eviction timer while the entry is parked. */
  parked: Lifetime;
}

const MAX_WARM_TERMINALS = 2;
/** Parked terminals an idle trim keeps: 0, since the backend PTY and replay
 * ring stay alive independently and parked xterms still hold scrollback +
 * MediaQueryList listeners. */
const IDLE_WARM_TERMINALS = 0;
const IDLE_EVICT_MS = 120_000;

const store = createStore();
const pool = store.collection(new Map<string, StoredWarmTerminal>());
// Panes removed during the current layout-teardown flush. `replaceLayoutItems`
// notifies `onPaneLayoutItemsRemoved` synchronously before Svelte's microtask
// unmounts `<TerminalBody>`, so `onDestroy` can call `parkWarmTerminal` after
// its pane's eviction already ran. Rejecting parks for panes in this
// set closes that teardown-order leak.
const removingPanes = store.collection(new Set<string>());
let removingEpoch = 0;

store.onReset(() => {
  for (const entry of pool.values()) disposeEntry(entry);
  removingEpoch++;
});

function evictRemovedPanes(paneIds: readonly string[]): void {
  for (const paneId of paneIds) {
    removingPanes.add(paneId);
    evictWhere((entry) => entry.paneId === paneId);
  }
  const epoch = ++removingEpoch;
  queueMicrotask(() => {
    queueMicrotask(() => {
      if (removingEpoch === epoch) removingPanes.clear();
    });
  });
}

function disposeEntry(entry: StoredWarmTerminal): void {
  entry.parked.dispose();
  entry.built.dispose();
}

export function parkWarmTerminal(entry: WarmTerminalEntry): void {
  if (removingPanes.has(entry.paneId)) {
    entry.built.dispose();
    return;
  }
  const existing = pool.get(entry.terminalID);
  if (existing) {
    pool.delete(entry.terminalID);
    disposeEntry(existing);
  }
  while (pool.size >= MAX_WARM_TERMINALS) {
    const oldestKey = pool.keys().next().value;
    if (oldestKey === undefined) break;
    const oldest = pool.get(oldestKey);
    pool.delete(oldestKey);
    if (oldest) disposeEntry(oldest);
  }
  // Release the WebGL2 context + CharAtlas canvases immediately on park so a
  // collapsed drawer holds zero GPU/WebGL resources while keeping scrollback warm.
  entry.built.releaseWebgl();
  const stored: StoredWarmTerminal = { ...entry, parked: createLifetime() };
  stored.parked.timeout(() => {
    if (pool.get(entry.terminalID) !== stored) return;
    pool.delete(entry.terminalID);
    stored.built.dispose();
  }, IDLE_EVICT_MS);
  pool.set(entry.terminalID, stored);
}

export function takeWarmTerminal(
  handle: object,
  terminalID: string,
): BuiltTerminal | null {
  const entry = pool.get(terminalID);
  if (!entry) return null;
  if (entry.handle !== handle || !(entry.built.hasWebgl || entry.built.canRestoreWebgl)) {
    pool.delete(terminalID);
    disposeEntry(entry);
    return null;
  }
  pool.delete(terminalID);
  entry.parked.dispose();
  return entry.built;
}

/** Disposes every parked terminal `match` selects. The store side evicts
 * through this (stores/terminalStore.svelte.ts `evictWarmTerminals`). */
function evictWhere(match: (entry: StoredWarmTerminal) => boolean): void {
  for (const [id, entry] of pool) {
    if (!match(entry)) continue;
    pool.delete(id);
    disposeEntry(entry);
  }
}

/** Disposes the least recently parked terminals past `keep`. */
function evictOldest(keep: number): void {
  let excess = pool.size - keep;
  for (const [id, entry] of pool) {
    if (excess <= 0) return;
    pool.delete(id);
    disposeEntry(entry);
    excess -= 1;
  }
}

const wiring = store.wiring((life) => {
  life.add(onPaneLayoutItemsRemoved(evictRemovedPanes));
  life.add(setWarmTerminalEvictor(evictWhere));
  life.add(registerIdleCacheTrimmer((mode) => evictOldest(mode === 'hidden' ? 0 : IDLE_WARM_TERMINALS)));
});

/** Installs the pool into the pane layout, the terminal store and the idle
 * trim. The pool is a lazy chunk the startup graph never loads, so it wires
 * itself as it loads. */
export function wireWarmTerminalPool(): () => void {
  return wiring();
}

wireWarmTerminalPool();
