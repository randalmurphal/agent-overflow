import { afterEach, describe, expect, it, vi } from 'vitest';
import { createLifetime } from './lifetime';

afterEach(() => {
  vi.useRealTimers();
});

function fakeObserver() {
  return {
    observe: vi.fn((_target: Element, _options?: { box?: string }) => {}),
    disconnect: vi.fn(),
  };
}

describe('createLifetime', () => {
  it('releases resources newest first', () => {
    const life = createLifetime();
    const order: string[] = [];
    life.add(() => order.push('a'));
    life.add(() => order.push('b'));
    life.child().add(() => order.push('child'));
    life.dispose();
    expect(order).toEqual(['child', 'b', 'a']);
  });

  it('disposes once, including from inside a cleanup', () => {
    const life = createLifetime();
    const cleanup = vi.fn(() => life.dispose());
    life.add(cleanup);
    life.dispose();
    life.dispose();
    expect(cleanup).toHaveBeenCalledTimes(1);
    expect(life.disposed).toBe(true);
    expect(life.size).toBe(0);
  });

  it('skips a resource that an earlier cleanup released', () => {
    const life = createLifetime();
    const sibling = vi.fn();
    const releaseSibling = life.add(sibling);
    life.add(() => releaseSibling());
    life.dispose();
    expect(sibling).toHaveBeenCalledTimes(1);
  });

  it('runs an early release once and drops it from the lifetime', () => {
    const life = createLifetime();
    const cleanup = vi.fn();
    const release = life.add(cleanup);
    release();
    release();
    expect(life.size).toBe(0);
    life.dispose();
    expect(cleanup).toHaveBeenCalledTimes(1);
  });

  it('keeps a cleanup added twice as two entries', () => {
    const life = createLifetime();
    const cleanup = vi.fn();
    life.add(cleanup);
    life.add(cleanup);
    life.dispose();
    expect(cleanup).toHaveBeenCalledTimes(2);
  });

  it('acquires nothing once disposed', () => {
    const life = createLifetime();
    life.dispose();
    const target = new EventTarget();
    const add = vi.spyOn(target, 'addEventListener');
    const setTimeoutStub = vi.fn();
    const setIntervalStub = vi.fn();
    vi.stubGlobal('setTimeout', setTimeoutStub);
    vi.stubGlobal('setInterval', setIntervalStub);
    const fn = vi.fn();
    const observer = fakeObserver();
    const cleanup = vi.fn();
    try {
      life.listen(target, 'ping', fn)();
      life.timeout(fn, 1);
      life.interval(fn, 1);
      expect(life.observe(observer, document.body)).toBe(observer);
      life.add(cleanup)();
      const kid = life.child();

      expect(add).not.toHaveBeenCalled();
      expect(setTimeoutStub).not.toHaveBeenCalled();
      expect(setIntervalStub).not.toHaveBeenCalled();
      expect(observer.observe).not.toHaveBeenCalled();
      expect(observer.disconnect).not.toHaveBeenCalled();
      expect(cleanup).toHaveBeenCalledTimes(1);
      expect(kid.disposed).toBe(true);
      expect(life.signal.aborted).toBe(true);
      expect(life.size).toBe(0);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('runs every cleanup when some throw, then rethrows', () => {
    const one = createLifetime();
    const ran = vi.fn();
    const boom = new Error('boom');
    one.add(ran);
    one.add(() => {
      throw boom;
    });
    expect(() => one.dispose()).toThrow(boom);
    expect(ran).toHaveBeenCalledTimes(1);

    const two = createLifetime();
    two.add(() => {
      throw new Error('first');
    });
    two.add(() => {
      throw new Error('second');
    });
    let thrown: unknown;
    try {
      two.dispose();
    } catch (err) {
      thrown = err;
    }
    expect(thrown).toBeInstanceOf(AggregateError);
    expect((thrown as AggregateError).errors.map((err: Error) => err.message)).toEqual(['second', 'first']);
    expect(two.disposed).toBe(true);
  });

  it('aborts its signal only after releasing everything it owns', () => {
    const life = createLifetime();
    const target = new EventTarget();
    const handler = vi.fn();
    life.listen(target, 'ping', handler);
    const kid = life.child();
    let kidDisposedAtAbort: boolean | null = null;
    life.signal.addEventListener('abort', () => {
      target.dispatchEvent(new Event('ping'));
      kidDisposedAtAbort = kid.disposed;
    });
    life.dispose();
    expect(handler).not.toHaveBeenCalled();
    expect(kidDisposedAtAbort).toBe(true);
  });

  it('aborts its signal even when a cleanup throws', () => {
    const life = createLifetime();
    const signal = life.signal;
    life.add(() => {
      throw new Error('boom');
    });
    expect(() => life.dispose()).toThrow('boom');
    expect(signal.aborted).toBe(true);
  });

  it('aborts its signal on dispose and allocates it only when read', () => {
    const life = createLifetime();
    const signal = life.signal;
    expect(life.signal).toBe(signal);
    expect(signal.aborted).toBe(false);
    life.dispose();
    expect(signal.aborted).toBe(true);
  });
});

describe('listen', () => {
  it('removes with the same handler and options it added', () => {
    const life = createLifetime();
    const target = new EventTarget();
    const add = vi.spyOn(target, 'addEventListener');
    const remove = vi.spyOn(target, 'removeEventListener');
    const handler = vi.fn();
    const options = { capture: true, passive: true };
    life.listen(target, 'ping', handler, options);
    target.dispatchEvent(new Event('ping'));
    life.dispose();
    target.dispatchEvent(new Event('ping'));

    expect(handler).toHaveBeenCalledTimes(1);
    expect(add).toHaveBeenCalledWith('ping', handler, options);
    expect(remove).toHaveBeenCalledWith('ping', handler, options);
    expect(add.mock.calls[0][1]).toBe(remove.mock.calls[0][1]);
    expect(add.mock.calls[0][2]).toBe(remove.mock.calls[0][2]);
  });

  it('registers nothing on a null target', () => {
    const life = createLifetime();
    life.listen(null, 'resize', () => {})();
    life.listen(undefined, 'resize', () => {});
    expect(life.size).toBe(0);
  });

  it('detaches a listener on early release', () => {
    const life = createLifetime();
    const target = new EventTarget();
    const handler = vi.fn();
    const release = life.listen(target, 'ping', handler);
    release();
    target.dispatchEvent(new Event('ping'));
    expect(handler).not.toHaveBeenCalled();
    expect(life.size).toBe(0);
  });

  it('rejects once and signal options at compile time', () => {
    const life = createLifetime();
    const target = new EventTarget();
    // @ts-expect-error once leaves a dead cleanup entry behind
    life.listen(target, 'ping', () => {}, { once: true });
    // @ts-expect-error a signal detaches without removeEventListener
    life.listen(target, 'ping', () => {}, { signal: new AbortController().signal });
    const typed: AddEventListenerOptions = { passive: true };
    // @ts-expect-error an options variable may carry once
    life.listen(target, 'ping', () => {}, typed);
    const inferred = { passive: true, once: true };
    // @ts-expect-error an inferred object carrying once is rejected too
    life.listen(target, 'ping', () => {}, inferred);
    life.listen(target, 'ping', () => {}, { passive: true, capture: true });
    life.dispose();
  });

  it('types handlers from the target event map', () => {
    const life = createLifetime();
    life.listen(window, 'keydown', (event) => {
      const key: string = event.key;
      void key;
    });
    life.listen(document.body, 'pointerdown', (event) => {
      const button: number = event.button;
      void button;
    });
    // @ts-expect-error a keydown carries a KeyboardEvent, not a PointerEvent
    life.listen(window, 'keydown', (event: PointerEvent) => void event);
    life.dispose();
  });
});

describe('listen on a socket', () => {
  // The shape of WebSocket, the native shell's PinnedSocket and the test
  // fake: event names limited to WebSocketEventMap, no options.
  class FakeSocket {
    readonly listeners = new Set<unknown>();
    addEventListener<K extends keyof WebSocketEventMap>(_type: K, listener: (event: WebSocketEventMap[K]) => void): void {
      this.listeners.add(listener);
    }
    removeEventListener<K extends keyof WebSocketEventMap>(_type: K, listener: (event: WebSocketEventMap[K]) => void): void {
      this.listeners.delete(listener);
    }
  }

  it('types socket handlers and detaches them at dispose', () => {
    const life = createLifetime();
    const socket = new FakeSocket();
    life.listen(socket, 'close', (event) => {
      const code: number = event.code;
      void code;
    });
    life.listen(socket, 'message', (event) => void event.data);
    expect(socket.listeners.size).toBe(2);
    life.dispose();
    expect(socket.listeners.size).toBe(0);
    // @ts-expect-error a socket emits no keydown
    life.listen(socket, 'keydown', () => {});
  });
});

describe('timers', () => {
  it('runs a timeout once and drops it after it fires', () => {
    vi.useFakeTimers();
    const life = createLifetime();
    const fn = vi.fn();
    life.timeout(fn, 100);
    expect(life.size).toBe(1);
    vi.advanceTimersByTime(100);
    expect(fn).toHaveBeenCalledTimes(1);
    expect(life.size).toBe(0);
  });

  it('cancels pending timeouts and intervals on dispose', () => {
    vi.useFakeTimers();
    const life = createLifetime();
    const fn = vi.fn();
    life.timeout(fn, 100);
    life.interval(fn, 50);
    life.dispose();
    vi.advanceTimersByTime(1_000);
    expect(fn).not.toHaveBeenCalled();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('cancels a timeout and an interval on early release', () => {
    vi.useFakeTimers();
    const life = createLifetime();
    const fn = vi.fn();
    life.timeout(fn, 100)();
    const stop = life.interval(fn, 50);
    vi.advanceTimersByTime(100);
    stop();
    vi.advanceTimersByTime(1_000);
    expect(fn).toHaveBeenCalledTimes(2);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('lets a timeout dispose its own lifetime', () => {
    vi.useFakeTimers();
    const life = createLifetime();
    const sibling = vi.fn();
    life.timeout(() => life.dispose(), 10);
    life.timeout(sibling, 20);
    vi.advanceTimersByTime(30);
    expect(life.disposed).toBe(true);
    expect(sibling).not.toHaveBeenCalled();
  });

  it('uses fake timers installed after the lifetime was created', () => {
    const life = createLifetime();
    vi.useFakeTimers();
    const fn = vi.fn();
    life.timeout(fn, 1_000);
    vi.advanceTimersByTime(1_000);
    expect(fn).toHaveBeenCalledTimes(1);
    life.dispose();
  });

  it('unrefs a Node timer on request and still fires it', () => {
    const timers = vi.spyOn(globalThis, 'setTimeout');
    const life = createLifetime();
    const fn = vi.fn();
    life.timeout(fn, 60_000);
    life.timeout(fn, 60_000, { unref: true });
    const [kept, unrefed] = timers.mock.results.map((result) => result.value as NodeJS.Timeout);
    expect(kept.hasRef()).toBe(true);
    expect(unrefed.hasRef()).toBe(false);
    life.dispose();
    timers.mockRestore();

    vi.useFakeTimers();
    const fires = createLifetime();
    fires.timeout(fn, 10, { unref: true });
    vi.advanceTimersByTime(10);
    expect(fn).toHaveBeenCalledTimes(1);
    expect(fires.size).toBe(0);
    fires.dispose();
  });

  it('holds only live entries across many transient timeouts and children', () => {
    vi.useFakeTimers();
    const life = createLifetime();
    life.add(() => {});
    for (let i = 0; i < 10_000; i++) {
      life.timeout(() => {}, 1);
      life.child().dispose();
    }
    vi.advanceTimersByTime(1);
    expect(life.size).toBe(1);
    life.dispose();
  });
});

describe('observe', () => {
  it('observes each target and disconnects once at dispose', () => {
    const life = createLifetime();
    const observer = fakeObserver();
    const a = document.createElement('div');
    const b = document.createElement('div');
    expect(life.observe(observer, a)).toBe(observer);
    life.observe(observer, b, { box: 'border-box' });
    expect(observer.observe.mock.calls).toEqual([[a], [b, { box: 'border-box' }]]);
    expect(life.size).toBe(1);
    life.dispose();
    expect(observer.disconnect).toHaveBeenCalledTimes(1);
  });

  it('checks observe arguments against the observer at compile time', () => {
    const life = createLifetime();
    const target = document.createElement('div');
    life.observe(new MutationObserver(() => {}), target, { childList: true });
    // @ts-expect-error a ResizeObserver observes an element
    life.observe(new ResizeObserver(() => {}), 'not an element');
    life.dispose();
  });
});

describe('child', () => {
  it('is disposed with its parent', () => {
    const life = createLifetime();
    const kid = life.child();
    const cleanup = vi.fn();
    kid.add(cleanup);
    life.dispose();
    expect(kid.disposed).toBe(true);
    expect(cleanup).toHaveBeenCalledTimes(1);
  });

  it('unlinks from its parent when disposed first', () => {
    const life = createLifetime();
    const kid = life.child();
    expect(life.size).toBe(1);
    kid.dispose();
    expect(life.size).toBe(0);
    expect(life.disposed).toBe(false);
  });
});
