import { describe, expect, it, vi } from 'vitest';
import { animateAndRelease, releaseAnimation } from './releaseAnimation';

interface FakeAnimation {
  effect: AnimationEffect | null;
  timeline: AnimationTimeline | null;
  onfinish: ((this: Animation, ev: Event) => unknown) | null;
  oncancel: ((this: Animation, ev: Event) => unknown) | null;
  cancelled: number;
  cancel(): void;
  finish(): void;
}

function makeFakeAnimation(target: unknown): FakeAnimation {
  return {
    effect: { target } as unknown as AnimationEffect,
    timeline: { currentTime: 0 } as unknown as AnimationTimeline,
    onfinish: null,
    oncancel: null,
    cancelled: 0,
    cancel() {
      this.cancelled += 1;
      if (typeof this.oncancel === 'function') {
        this.oncancel.call(this as unknown as Animation, new Event('cancel'));
      }
    },
    finish() {
      if (typeof this.onfinish === 'function') {
        this.onfinish.call(this as unknown as Animation, new Event('finish'));
      }
    },
  };
}

describe('releaseAnimation', () => {
  it('clears handlers before cancelling and detaches effect and timeline', () => {
    const order: string[] = [];
    const anim = makeFakeAnimation({});
    anim.onfinish = () => order.push('onfinish');
    anim.oncancel = () => order.push('oncancel');
    anim.cancel = () => {
      order.push(`cancel:${anim.onfinish === null && anim.oncancel === null}`);
      anim.cancelled += 1;
    };

    releaseAnimation(anim as unknown as Animation);

    expect(order).toEqual(['cancel:true']);
    expect(anim.cancelled).toBe(1);
    expect(anim.effect).toBeNull();
    expect(anim.timeline).toBeNull();
    expect(anim.onfinish).toBeNull();
    expect(anim.oncancel).toBeNull();
  });

  it('ignores getter-only timeline errors', () => {
    const anim = makeFakeAnimation({});
    Object.defineProperty(anim, 'timeline', {
      configurable: true,
      get: () => ({ currentTime: 0 }),
    });

    expect(() => releaseAnimation(anim as unknown as Animation)).not.toThrow();
    expect(anim.effect).toBeNull();
  });
});

describe('animateAndRelease', () => {
  it('releases on finish and calls onDone once, even if release() is called afterward', () => {
    const anim = makeFakeAnimation({});
    const target = {
      animate: vi.fn(() => anim as unknown as Animation),
    } as unknown as Animatable;
    const onDone = vi.fn();

    const handle = animateAndRelease(target, [{ opacity: 0 }, { opacity: 1 }], { duration: 100 }, onDone);
    expect(handle.animation).toBe(anim);
    expect(target.animate).toHaveBeenCalledWith([{ opacity: 0 }, { opacity: 1 }], { duration: 100 });

    anim.finish();
    expect(anim.cancelled).toBe(1);
    expect(anim.effect).toBeNull();
    expect(anim.timeline).toBeNull();
    expect(anim.onfinish).toBeNull();
    expect(onDone).toHaveBeenCalledTimes(1);
    expect(onDone).toHaveBeenCalledWith(anim);

    // Calling release() again after finish is a no-op.
    handle.release();
    expect(anim.cancelled).toBe(1);
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it('releases immediately on manual release() and does not invoke onDone twice', () => {
    const anim = makeFakeAnimation({});
    const target = {
      animate: vi.fn(() => anim as unknown as Animation),
    } as unknown as Animatable;
    const onDone = vi.fn();

    const handle = animateAndRelease(target, [{ opacity: 1 }], 50, onDone);
    handle.release();
    expect(anim.cancelled).toBe(1);
    expect(anim.effect).toBeNull();
    expect(anim.timeline).toBeNull();
    expect(onDone).toHaveBeenCalledTimes(1);

    // Late finish or duplicate release does nothing.
    anim.finish();
    handle.release();
    expect(anim.cancelled).toBe(1);
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it('releases and calls onDone once when cancelled externally', () => {
    const anim = makeFakeAnimation({});
    const target = {
      animate: vi.fn(() => anim as unknown as Animation),
    } as unknown as Animatable;
    const onDone = vi.fn();

    const handle = animateAndRelease(target, [{ opacity: 1 }], 50, onDone);
    anim.cancel();
    expect(anim.effect).toBeNull();
    expect(anim.timeline).toBeNull();
    expect(anim.onfinish).toBeNull();
    expect(anim.oncancel).toBeNull();
    expect(onDone).toHaveBeenCalledTimes(1);
    expect(onDone).toHaveBeenCalledWith(anim);

    // Subsequent release() or finish() is a no-op.
    handle.release();
    anim.finish();
    expect(onDone).toHaveBeenCalledTimes(1);
  });
});
