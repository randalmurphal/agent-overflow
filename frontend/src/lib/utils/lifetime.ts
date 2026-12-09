// One owner for the listeners, timers, observers and cleanups that start
// and stop together. Register each resource as it is acquired; `dispose()`
// releases everything still live, newest first.
//
//   $effect(() => {
//     const life = createLifetime();
//     life.listen(window, 'resize', refit, { passive: true });
//     life.observe(new ResizeObserver(refit), anchor);
//     return life.dispose;
//   });
//
// A disposed lifetime fails closed: `listen`, `timeout`, `interval` and
// `observe` acquire nothing, `add` runs its cleanup at once, `child()` is
// born disposed and `signal` is already aborted. Code that resumes after an
// `await` can register without checking `disposed` first.
//
// Timer and listener calls resolve the platform functions at call time, and
// listeners are detached with `removeEventListener` (never an abort signal),
// so fake timers and the test worker's listener tracking see every resource.

/**
 * `once` would leave a dead cleanup entry; `signal` would detach without
 * `removeEventListener`. A one-shot listener releases itself:
 * `const off = life.listen(target, type, (event) => { off(); ... })`.
 */
export type LifetimeListenOptions =
  | boolean
  | (Omit<AddEventListenerOptions, 'once' | 'signal'> & { once?: never; signal?: never });

/** `unref`: a Node timer does not keep its process alive (a no-op on a browser timer id). */
export interface LifetimeTimeoutOptions {
  unref?: boolean;
}

type Release = () => void;
type Observing = { observe(...args: never[]): void; disconnect(): void };
type Handler<T, E> = ((this: T, event: E) => unknown) | { handleEvent(event: E): unknown };
type ListenTarget = Pick<EventTarget, 'addEventListener' | 'removeEventListener'>;

/** A socket's events: the browser `WebSocket`, the native shell's `PinnedSocket` and the test fake. */
export interface WebSocketEventTarget {
  addEventListener<K extends keyof WebSocketEventMap>(type: K, listener: (event: WebSocketEventMap[K]) => void): void;
  removeEventListener<K extends keyof WebSocketEventMap>(type: K, listener: (event: WebSocketEventMap[K]) => void): void;
}

export interface Lifetime {
  readonly disposed: boolean;
  /** Live resources still owned; 0 once disposed. */
  readonly size: number;
  /** Aborted once dispose has released every resource. Allocated on first read. */
  readonly signal: AbortSignal;
  /** Runs `cleanup` at dispose, or now if already disposed. The returned release runs it early, at most once. */
  add(cleanup: () => void): Release;
  /** Adds `handler` until dispose or release. A null target (an absent `visualViewport`) registers nothing. */
  listen<K extends keyof WindowEventMap>(target: Window | null | undefined, type: K, handler: Handler<Window, WindowEventMap[K]>, options?: LifetimeListenOptions): Release;
  listen<K extends keyof DocumentEventMap>(target: Document | null | undefined, type: K, handler: Handler<Document, DocumentEventMap[K]>, options?: LifetimeListenOptions): Release;
  listen<K extends keyof HTMLElementEventMap>(target: HTMLElement | null | undefined, type: K, handler: Handler<HTMLElement, HTMLElementEventMap[K]>, options?: LifetimeListenOptions): Release;
  listen<K extends keyof VisualViewportEventMap>(target: VisualViewport | null | undefined, type: K, handler: Handler<VisualViewport, VisualViewportEventMap[K]>, options?: LifetimeListenOptions): Release;
  listen<K extends keyof MediaQueryListEventMap>(target: MediaQueryList | null | undefined, type: K, handler: Handler<MediaQueryList, MediaQueryListEventMap[K]>, options?: LifetimeListenOptions): Release;
  listen<K extends keyof WebSocketEventMap>(target: WebSocketEventTarget | null | undefined, type: K, handler: (event: WebSocketEventMap[K]) => void): Release;
  listen(target: EventTarget | null | undefined, type: string, handler: EventListenerOrEventListenerObject, options?: LifetimeListenOptions): Release;
  /** Runs `fn` once after `ms` unless released or disposed first. */
  timeout(fn: () => void, ms: number, options?: LifetimeTimeoutOptions): Release;
  /** Runs `fn` every `ms` until released or disposed. */
  interval(fn: () => void, ms: number): Release;
  /** Calls `observer.observe(...args)` and disconnects the observer at dispose. Returns `observer`. */
  observe<O extends Observing>(observer: O, ...args: Parameters<O['observe']>): O;
  /** A lifetime disposed with this one, and unlinked from it when disposed first. */
  child(): Lifetime;
  /**
   * Releases every live resource, newest first. Idempotent and safe to call
   * from inside a cleanup. A throwing cleanup does not stop the rest; its
   * error is rethrown afterwards (several as an `AggregateError`). Bound, so
   * `return life.dispose` works as an effect teardown.
   */
  readonly dispose: () => void;
}

const NOOP: Release = () => {};

class LifetimeImpl implements Lifetime {
  // Each entry is the release function handed to the caller. It deletes
  // itself before running, so it runs once whether called early or here.
  #live: Set<Release> | null = new Set();
  #observed: Set<object> | null = null;
  #controller: AbortController | null = null;

  get disposed(): boolean {
    return this.#live === null;
  }

  get size(): number {
    return this.#live?.size ?? 0;
  }

  get signal(): AbortSignal {
    if (this.#controller === null) {
      this.#controller = new AbortController();
      if (this.#live === null) this.#controller.abort();
    }
    return this.#controller.signal;
  }

  add(cleanup: () => void): Release {
    const live = this.#live;
    if (live === null) {
      cleanup();
      return NOOP;
    }
    const release = (): void => {
      if (live.delete(release)) cleanup();
    };
    live.add(release);
    return release;
  }

  // One signature for every overload: each typed handler is a DOM listener.
  listen(target: ListenTarget | null | undefined, type: string, handler: Handler<never, never>, options?: LifetimeListenOptions): Release {
    if (!target || this.#live === null) return NOOP;
    const listener = handler as EventListenerOrEventListenerObject;
    target.addEventListener(type, listener, options);
    return this.add(() => target.removeEventListener(type, listener, options));
  }

  timeout(fn: () => void, ms: number, options?: LifetimeTimeoutOptions): Release {
    const live = this.#live;
    if (live === null) return NOOP;
    const release = (): void => {
      if (live.delete(release)) clearTimeout(handle);
    };
    const handle = setTimeout(() => {
      if (live.delete(release)) fn();
    }, ms);
    if (options?.unref) (handle as { unref?: () => void }).unref?.();
    live.add(release);
    return release;
  }

  interval(fn: () => void, ms: number): Release {
    if (this.#live === null) return NOOP;
    const handle = setInterval(fn, ms);
    return this.add(() => clearInterval(handle));
  }

  observe<O extends Observing>(observer: O, ...args: Parameters<O['observe']>): O {
    if (this.#live === null) return observer;
    const observed = (this.#observed ??= new Set());
    if (!observed.has(observer)) {
      observed.add(observer);
      this.add(() => observer.disconnect());
    }
    observer.observe(...(args as never[]));
    return observer;
  }

  child(): Lifetime {
    const kid = new LifetimeImpl();
    kid.add(this.add(kid.dispose));
    return kid;
  }

  readonly dispose = (): void => {
    const live = this.#live;
    if (live === null) return;
    this.#live = null;
    this.#observed = null;
    const releases = [...live];
    let errors: unknown[] | null = null;
    for (let i = releases.length - 1; i >= 0; i--) {
      try {
        releases[i]();
      } catch (err) {
        (errors ??= []).push(err);
      }
    }
    // After the releases, so an abort handler runs with nothing still attached.
    this.#controller?.abort();
    if (errors === null) return;
    if (errors.length === 1) throw errors[0];
    throw new AggregateError(errors, 'lifetime dispose failed');
  };
}

export function createLifetime(): Lifetime {
  return new LifetimeImpl();
}
