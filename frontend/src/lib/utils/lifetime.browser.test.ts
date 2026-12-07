// Lifetime against real Chromium event dispatch and observers: options
// survive the round trip to removeEventListener, a listener removed during
// dispatch does not run, and observers deliver nothing after dispose.

import { afterEach, describe, expect, it } from 'vitest';
import { waitFor } from '../../test/helpers/browserFrames';
import { createLifetime } from './lifetime';

const made: HTMLElement[] = [];
afterEach(() => {
  for (const el of made.splice(0)) el.remove();
});

function box(): HTMLDivElement {
  const el = document.createElement('div');
  el.style.cssText = 'width: 40px; height: 40px;';
  document.body.appendChild(el);
  made.push(el);
  return el;
}

const frames = () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));

describe('listen', () => {
  it('keeps a passive listener passive and removes it', () => {
    const life = createLifetime();
    const el = box();
    let calls = 0;
    life.listen(el, 'wheel', (event) => {
      calls += 1;
      event.preventDefault();
    }, { passive: true });
    const event = new WheelEvent('wheel', { cancelable: true });
    el.dispatchEvent(event);
    expect(event.defaultPrevented).toBe(false);
    life.dispose();
    el.dispatchEvent(new WheelEvent('wheel', { cancelable: true }));
    expect(calls).toBe(1);
  });

  it('removes a capture and a bubble registration of one handler independently', () => {
    const life = createLifetime();
    const parent = box();
    const child = document.createElement('span');
    parent.appendChild(child);
    const phases: number[] = [];
    const handler = (event: Event) => phases.push(event.eventPhase);
    const releaseCapture = life.listen(parent, 'click', handler, { capture: true, passive: true });
    life.listen(parent, 'click', handler);
    child.click();
    expect(phases).toEqual([Event.CAPTURING_PHASE, Event.BUBBLING_PHASE]);
    releaseCapture();
    child.click();
    expect(phases.slice(2)).toEqual([Event.BUBBLING_PHASE]);
    life.dispose();
    child.click();
    expect(phases).toHaveLength(3);
  });

  it('skips the lifetime\'s later listeners when one disposes it mid-dispatch', () => {
    const life = createLifetime();
    const el = box();
    let later = 0;
    life.listen(el, 'click', () => life.dispose());
    life.listen(el, 'click', () => {
      later += 1;
    });
    el.click();
    expect(later).toBe(0);
  });
});

describe('observe', () => {
  it('stops ResizeObserver delivery at dispose', async () => {
    const life = createLifetime();
    const el = box();
    let calls = 0;
    life.observe(new ResizeObserver(() => {
      calls += 1;
    }), el);
    await waitFor(() => calls === 1, 'the initial resize observation');
    life.dispose();
    el.style.width = '80px';
    await frames();
    expect(calls).toBe(1);
  });

  it('stops IntersectionObserver delivery at dispose', async () => {
    const life = createLifetime();
    const el = box();
    let calls = 0;
    life.observe(new IntersectionObserver(() => {
      calls += 1;
    }), el);
    await waitFor(() => calls === 1, 'the initial intersection observation');
    life.dispose();
    el.style.display = 'none';
    await frames();
    expect(calls).toBe(1);
  });

  it('stops MutationObserver delivery at dispose', async () => {
    const life = createLifetime();
    const el = box();
    let calls = 0;
    life.observe(new MutationObserver(() => {
      calls += 1;
    }), el, { childList: true });
    el.appendChild(document.createElement('i'));
    await waitFor(() => calls === 1, 'the first mutation record');
    life.dispose();
    el.appendChild(document.createElement('i'));
    await frames();
    expect(calls).toBe(1);
  });
});
