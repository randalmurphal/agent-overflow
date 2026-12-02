// Per-turn working-indicator picks: which label and which sprite a working
// turn shows. Both are deterministic over (threadId, turnKey) via a hash,
// so re-renders, pane remounts, and thread switches re-derive the same pick
// instead of rerolling mid-turn.
//
// Between a queued send and the next turn's registration there is a working
// chip with no ActiveTurn. `stableTurnKey` hands back a bridge key that the
// registered turn adopts, so the label and sprite hold steady across the gap.

import { fnv1a32 } from '../utils/fnv1a';

/**
 * Pick one entry from a pool, stable for a given (threadId, turnKey, salt).
 * The salt keeps the label pick and the sprite pick independent even when
 * their pool sizes share a factor.
 */
export function pickFromPool<T>(pool: readonly T[], threadId: string, turnKey: string, salt: string): T | null {
  if (pool.length === 0) return null;
  return pool[fnv1a32(`${salt}:${threadId}:${turnKey}`) % pool.length] ?? null;
}

/**
 * Assemble the working-label pool for a turn: built-ins unless disabled, plus
 * the user's custom labels. An empty assembled pool falls back to "Working".
 */
export function assembleLabelPool(
  builtins: readonly string[],
  custom: readonly string[],
  builtinsDisabled: boolean,
): readonly string[] {
  const base = builtinsDisabled ? [] : builtins;
  if (custom.length === 0) return base;
  return [...base, ...custom];
}

// threadId -> the current working session's pick entry. `turnId` is null
// while the session is still a bridge (queued send, no registered turn yet)
// and adopts the turn id when the provider registers it.
interface PickEntry {
  turnId: string | null;
  key: string;
}
const pickEntries = new Map<string, PickEntry>();
let bridgeNonce = 0;

/**
 * The identity picks hash over: one per working session, where a session is
 * the bridge (queued send, no ActiveTurn yet) plus the turn it becomes. The
 * bridge mints the key and the turn adopts it so the activity rail's working
 * chip does not change width across the send handoff.
 */
export function stableTurnKey(threadId: string, activeTurnId: string | null): string {
  const entry = pickEntries.get(threadId);
  if (activeTurnId === null) {
    if (entry !== undefined && entry.turnId === null) return entry.key;
    bridgeNonce += 1;
    const minted: PickEntry = { turnId: null, key: `bridge:${bridgeNonce}` };
    pickEntries.set(threadId, minted);
    return minted.key;
  }
  if (entry !== undefined) {
    if (entry.turnId === null) {
      entry.turnId = activeTurnId;
      return entry.key;
    }
    if (entry.turnId === activeTurnId) return entry.key;
  }
  const fresh: PickEntry = { turnId: activeTurnId, key: activeTurnId };
  pickEntries.set(threadId, fresh);
  return fresh.key;
}

/** Test seam: forget working-session memory. */
export function __resetWorkingPickForTest(): void {
  pickEntries.clear();
  bridgeNonce = 0;
}
