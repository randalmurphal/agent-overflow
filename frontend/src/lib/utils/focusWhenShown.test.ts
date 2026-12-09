import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { focusWhenShown } from './focusWhenShown';

describe('focusWhenShown', () => {
  let target: HTMLButtonElement;
  let other: HTMLInputElement;
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['requestAnimationFrame', 'cancelAnimationFrame'] });
    target = document.createElement('button');
    other = document.createElement('input');
    document.body.append(other);
  });
  afterEach(() => {
    target.remove();
    other.remove();
  });

  it('retries each frame until the element can take focus, then runs onFocused once', () => {
    const focused = vi.fn();
    focusWhenShown(() => target, focused);
    expect(focused).not.toHaveBeenCalled();
    document.body.append(target);
    vi.advanceTimersToNextFrame();
    expect(document.activeElement).toBe(target);
    expect(focused).toHaveBeenCalledExactlyOnceWith(target);
    vi.advanceTimersToNextFrame();
    expect(focused).toHaveBeenCalledTimes(1);
  });

  it('stops for good when cancelled: no later frame focuses and a focus elsewhere is left alone', () => {
    const focused = vi.fn();
    const cancel = focusWhenShown(() => target, focused);
    cancel();
    cancel();
    document.body.append(target);
    vi.advanceTimersToNextFrame();
    expect(document.activeElement).not.toBe(target);
    expect(focused).not.toHaveBeenCalled();
  });

  it('gives up when focus moves to another element meanwhile', () => {
    const focused = vi.fn();
    focusWhenShown(() => target, focused);
    other.focus();
    document.body.append(target);
    vi.advanceTimersToNextFrame();
    expect(document.activeElement).toBe(other);
    expect(focused).not.toHaveBeenCalled();
  });

  it('gives up after its frame budget', () => {
    const focused = vi.fn();
    focusWhenShown(() => target, focused, 2);
    vi.advanceTimersToNextFrame();
    vi.advanceTimersToNextFrame();
    vi.advanceTimersToNextFrame();
    document.body.append(target);
    vi.advanceTimersToNextFrame();
    expect(focused).not.toHaveBeenCalled();
  });
});
