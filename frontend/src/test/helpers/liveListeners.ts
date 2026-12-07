import { vi } from 'vitest';

type Listener = EventListenerOrEventListenerObject | null;

function capture(options: unknown): boolean {
  return typeof options === 'boolean' ? options : Boolean((options as { capture?: boolean } | undefined)?.capture);
}

/**
 * Counts the listeners registered on `targets` from now on that are still
 * attached. A registration is its target, type, listener and capture flag,
 * as the DOM identifies it, so a remove that matches nothing does not count.
 * `restore()` puts the targets' methods back.
 */
export function trackLiveListeners(...targets: Array<EventTarget | null | undefined>): { live(): number; restore(): void } {
  const registered = new Map<EventTarget, Map<Listener, Set<string>>>();
  const spies: Array<{ mockRestore(): void }> = [];
  for (const target of targets) {
    if (!target) continue;
    const byListener = new Map<Listener, Set<string>>();
    registered.set(target, byListener);
    const add = target.addEventListener;
    const remove = target.removeEventListener;
    spies.push(vi.spyOn(target, 'addEventListener').mockImplementation(function (this: EventTarget, type, listener, options) {
      const keys = byListener.get(listener) ?? new Set<string>();
      byListener.set(listener, keys);
      keys.add(`${type}|${capture(options)}`);
      add.call(this, type, listener, options);
    }));
    spies.push(vi.spyOn(target, 'removeEventListener').mockImplementation(function (this: EventTarget, type, listener, options) {
      byListener.get(listener)?.delete(`${type}|${capture(options)}`);
      remove.call(this, type, listener, options);
    }));
  }
  return {
    live() {
      let total = 0;
      for (const byListener of registered.values()) {
        for (const keys of byListener.values()) total += keys.size;
      }
      return total;
    },
    restore() {
      for (const spy of spies.splice(0)) spy.mockRestore();
    },
  };
}
