import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { delegatedSeenActivation, seenActivation } from './seenActivation';

let detach: (() => void) | null = null;
const made: HTMLElement[] = [];

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  detach?.();
  detach = null;
  for (const el of made.splice(0)) el.remove();
  vi.useRealTimers();
});

function element(tag = 'button'): HTMLElement {
  const el = document.createElement(tag);
  document.body.appendChild(el);
  made.push(el);
  return el;
}

const press = (node: Element, button = 0) => node.dispatchEvent(new PointerEvent('pointerdown', { button, bubbles: true }));
const release = () => window.dispatchEvent(new PointerEvent('pointerup', { bubbles: true }));
const key = (node: Element, type: 'keydown' | 'keyup', name: string, repeat = false) =>
  node.dispatchEvent(new KeyboardEvent(type, { key: name, repeat, bubbles: true }));
const click = (node: Element) => node.dispatchEvent(new MouseEvent('click', { bubbles: true }));

/** Window listeners still registered after `fn`, replaying adds and removes in call order. */
function liveWindowListeners(fn: () => void): number {
  const add = vi.spyOn(window, 'addEventListener');
  const remove = vi.spyOn(window, 'removeEventListener');
  try {
    fn();
    const capture = (options: unknown) => (typeof options === 'boolean' ? options : Boolean((options as { capture?: boolean } | undefined)?.capture));
    const calls = [
      ...add.mock.calls.map((args, i) => ({ order: add.mock.invocationCallOrder[i], live: true, args })),
      ...remove.mock.calls.map((args, i) => ({ order: remove.mock.invocationCallOrder[i], live: false, args })),
    ].sort((a, b) => a.order - b.order);
    const live = new Map<unknown, Set<string>>();
    for (const { live: adding, args: [type, listener, options] } of calls) {
      const keys = live.get(listener) ?? new Set<string>();
      live.set(listener, keys);
      const id = `${type}|${capture(options)}`;
      if (adding) keys.add(id);
      else keys.delete(id);
    }
    return [...live.values()].reduce((total, keys) => total + keys.size, 0);
  } finally {
    add.mockRestore();
    remove.mockRestore();
  }
}

function setup() {
  let current = 'before';
  const runs: string[] = [];
  const node = element();
  const attach = seenActivation(() => current, (seen) => runs.push(seen));
  detach = attach(node) as () => void;
  return { node, runs, set: (value: string) => (current = value) };
}

describe('seenActivation', () => {
  it('runs a click with what was read at the press', () => {
    const { node, runs, set } = setup();
    press(node);
    set('after');
    release();
    click(node);
    expect(runs).toEqual(['before']);
  });

  it('reads at the click when nothing was pressed', () => {
    const { node, runs, set } = setup();
    set('after');
    click(node);
    expect(runs).toEqual(['after']);
  });

  it('ignores a non-primary press', () => {
    const { node, runs, set } = setup();
    press(node, 2);
    set('after');
    click(node);
    expect(runs).toEqual(['after']);
  });

  it('retires a press released without a click by the next task', () => {
    const { node, runs, set } = setup();
    press(node);
    set('after');
    release();
    vi.advanceTimersByTime(0);
    click(node);
    expect(runs).toEqual(['after']);
  });

  it('retires on pointercancel and on blur', () => {
    const { node, runs, set } = setup();
    press(node);
    set('cancelled');
    window.dispatchEvent(new PointerEvent('pointercancel'));
    click(node);
    press(node);
    set('blurred');
    node.dispatchEvent(new FocusEvent('blur'));
    click(node);
    expect(runs).toEqual(['cancelled', 'blurred']);
  });

  it('captures at the first keydown of a held key', () => {
    const { node, runs, set } = setup();
    key(node, 'keydown', 'Enter');
    set('after');
    key(node, 'keydown', 'Enter', true);
    click(node);
    key(node, 'keydown', ' ');
    set('later');
    key(node, 'keyup', ' ');
    vi.advanceTimersByTime(0);
    click(node);
    expect(runs).toEqual(['before', 'later']);
  });

  it('removes every listener on detach, mid-activation included', () => {
    const { node, runs } = setup();
    const remaining = liveWindowListeners(() => {
      press(node);
      detach?.();
      detach = null;
    });
    expect(remaining).toBe(0);
    release();
    vi.advanceTimersByTime(0);
    click(node);
    expect(runs).toEqual([]);
  });

  it('reattaches cleanly after detach', () => {
    const { node, runs } = setup();
    detach?.();
    const attach = seenActivation(() => 'again', (seen) => runs.push(seen));
    detach = attach(node) as () => void;
    press(node);
    click(node);
    expect(runs).toEqual(['again']);
  });
});

function setupDelegated() {
  const values = new Map<HTMLElement, string | null>();
  const runs: string[] = [];
  const container = element('div');
  const control = (value: string | null) => {
    const button = document.createElement('button');
    container.appendChild(button);
    values.set(button, value);
    return button;
  };
  const attach = delegatedSeenActivation(
    (target) => (target instanceof HTMLElement && values.has(target) ? target : null),
    (el) => values.get(el) ?? null,
    (seen) => runs.push(seen),
  );
  detach = attach(container) as () => void;
  return { container, control, runs, set: (el: HTMLElement, value: string | null) => values.set(el, value) };
}

describe('delegatedSeenActivation', () => {
  it('runs a click with what its control read at the press', () => {
    const { control, runs, set } = setupDelegated();
    const a = control('a');
    press(a);
    set(a, 'a2');
    release();
    click(a);
    expect(runs).toEqual(['a']);
  });

  it('reads a different control at its own click', () => {
    const { control, runs, set } = setupDelegated();
    const a = control('a');
    const b = control('b');
    press(a);
    set(b, 'b2');
    click(b);
    expect(runs).toEqual(['b2']);
  });

  it('does not run when the control reads null', () => {
    const { control, runs } = setupDelegated();
    const a = control(null);
    press(a);
    click(a);
    expect(runs).toEqual([]);
  });

  it('retires when the seen control loses focus or the press ends without a click', () => {
    const { control, runs, set } = setupDelegated();
    const a = control('a');
    press(a);
    set(a, 'focus');
    a.dispatchEvent(new FocusEvent('focusout', { bubbles: true }));
    click(a);
    press(a);
    set(a, 'released');
    release();
    vi.advanceTimersByTime(0);
    click(a);
    expect(runs).toEqual(['focus', 'released']);
  });

  it('keeps the first capture across a held key on the same control', () => {
    const { control, runs, set } = setupDelegated();
    const a = control('a');
    key(a, 'keydown', 'Enter');
    set(a, 'a2');
    key(a, 'keydown', 'Enter', true);
    click(a);
    expect(runs).toEqual(['a']);
  });

  it('removes every listener on detach, mid-activation included', () => {
    const { control, runs } = setupDelegated();
    const a = control('a');
    const remaining = liveWindowListeners(() => {
      press(a);
      detach?.();
      detach = null;
    });
    expect(remaining).toBe(0);
    click(a);
    expect(runs).toEqual([]);
  });
});
