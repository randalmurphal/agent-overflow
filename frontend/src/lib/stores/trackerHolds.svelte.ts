// The held entries of a tracker store: one entry per key, made and read
// by the first holder, shared by every later one, and gone when the last
// releases it. A store keeps what an entry holds and how it reads; this
// keeps who holds it and when it leaves.
//
// These stores are not `entityStore` entries: a value stays across a
// disconnect and is read again on reconnect, a failed read has no retry
// curve, a read is asked while disconnected, an entry is several fields
// with an error object beside its value, and no backend resource is
// acquired or released with the hold.
//
// An entry leaves in one place, whatever took it away (the last release,
// its computer detaching, `clear`): it is deleted from the map, then told
// with `drop()`. A release that comes after its entry left, or after
// another entry took its key, touches nothing.

import { untrack } from 'svelte';
import { SvelteMap } from 'svelte/reactivity';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { attachedBackends, onBackendsChanged } from '../transport/backends';

export interface HeldEntry {
  /** Called when the first holder takes a new entry. */
  read(): Promise<void>;
  /** Called once, when the entry leaves; nothing it started may land after it. */
  drop?(): void;
}

export interface TrackerHoldsPolicy<E> {
  /**
   * The computer an entry lives on: it leaves when that computer is
   * detached. The page's own computer (HOME) never is.
   */
  computerOf?: (entry: E) => BackendKey;
  /** Started when the first entry is held; the function it returns runs when the last leaves. */
  whileAnyHeld?: () => () => void;
}

export interface TrackerHold<E> {
  readonly entry: E;
  /** Releases this hold; a second call does nothing. */
  readonly release: () => void;
}

export interface TrackerHolds<K, E> {
  /**
   * Holds `key`'s entry, making and reading it when nobody holds it. Reads
   * nothing reactively, so an effect that holds depends only on its own
   * reads.
   */
  hold(key: K, make: () => E): TrackerHold<E>;
  /** `key`'s entry while held. Reactive. */
  get(key: K): E | undefined;
  /** Every held entry. Reactive. */
  values(): IterableIterator<E>;
  /** Every entry leaves (test reset). */
  clear(): void;
}

interface Slot<E> {
  readonly entry: E;
  holders: number;
}

export function createTrackerHolds<K, E extends HeldEntry>(policy: TrackerHoldsPolicy<E> = {}): TrackerHolds<K, E> {
  const slots = new SvelteMap<K, Slot<E>>();
  const { computerOf, whileAnyHeld } = policy;
  let stopWhileHeld: (() => void) | null = null;

  function leave(key: K, slot: Slot<E>): void {
    untrack(() => {
      if (slots.get(key) !== slot) return;
      slots.delete(key);
      slot.entry.drop?.();
      if (slots.size === 0 && stopWhileHeld !== null) {
        const stop = stopWhileHeld;
        stopWhileHeld = null;
        stop();
      }
    });
  }

  if (computerOf) {
    onBackendsChanged(() => {
      untrack(() => {
        if (slots.size === 0) return;
        const attached = attachedBackends();
        for (const [key, slot] of slots) {
          const computer = computerOf(slot.entry);
          if (computer !== HOME_BACKEND && !attached.some((b) => b.id === computer)) leave(key, slot);
        }
      });
    });
  }

  return {
    hold(key, make) {
      return untrack(() => {
        let slot = slots.get(key);
        const made = slot === undefined;
        if (slot === undefined) {
          slot = { entry: make(), holders: 0 };
          slots.set(key, slot);
          if (whileAnyHeld && stopWhileHeld === null) stopWhileHeld = whileAnyHeld();
        }
        slot.holders += 1;
        if (made) void slot.entry.read();
        const mine = slot;
        let released = false;
        return {
          entry: mine.entry,
          release: () => {
            if (released) return;
            released = true;
            mine.holders -= 1;
            if (mine.holders === 0) leave(key, mine);
          },
        };
      });
    },
    get(key) {
      return slots.get(key)?.entry;
    },
    *values() {
      for (const slot of slots.values()) yield slot.entry;
    },
    clear() {
      untrack(() => {
        for (const [key, slot] of slots) leave(key, slot);
      });
    },
  };
}
