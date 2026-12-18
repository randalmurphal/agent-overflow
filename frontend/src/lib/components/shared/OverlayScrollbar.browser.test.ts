import { afterEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { mount, tick, unmount } from 'svelte';
import '../../../app.css';
import { createMeasuredScrollLayout } from '../../utils/scroll/layout';
import OverlayScrollbar from './OverlayScrollbar.svelte';
import { readScrollMetrics, ScrollbarGeometry } from '../../utils/scroll/overlayScrollbar';
import { waitFor } from '../../../test/helpers/browserFrames';

const cleanups: Array<() => void> = [];

afterEach(() => {
  while (cleanups.length > 0) cleanups.pop()?.();
  document.body.innerHTML = '';
});

function mountOutsidePlacementScrollbar(restoreRange = () => {}): {
  column: HTMLDivElement;
  clipHost: HTMLDivElement;
  scroller: HTMLDivElement;
  track: HTMLElement;
} {
  // Mirrors ActivityRun / SubagentBodyClip geometry: an outer padded column
  // encloses the relative clip host, and <OverlayScrollbar> uses its default
  // `inset-y-0 -right-3 w-1.5` placement hanging 12px outside `clipHost`.
  const column = document.createElement('div');
  column.style.width = '300px';
  column.style.padding = '16px 24px 16px 16px';
  column.style.boxSizing = 'border-box';
  document.body.appendChild(column);

  const clipHost = document.createElement('div');
  clipHost.className = 'relative';
  clipHost.style.width = '240px';
  clipHost.style.height = '160px';
  column.appendChild(clipHost);

  const scroller = document.createElement('div');
  scroller.style.width = '100%';
  scroller.style.height = '100%';
  scroller.style.overflowY = 'auto';
  const filler = document.createElement('div');
  filler.style.height = '800px';
  scroller.appendChild(filler);
  clipHost.appendChild(scroller);

  const geometry = new ScrollbarGeometry();
  const report = () => geometry.handleScroll(scroller.scrollTop);
  scroller.addEventListener('scroll', report);
  cleanups.push(() => scroller.removeEventListener('scroll', report));
  const metrics = readScrollMetrics(scroller);
  geometry.update(metrics);

  const app = mount(OverlayScrollbar, {
    target: clipHost,
    props: {
      target: scroller,
      control: {
        geometry,
        following: false,
        restoreRange,
        begin() {},
        scrollTo(top) { scroller.scrollTop = top; },
        end() {},
      },
      ariaLabel: 'Scroll nested clip',
    },
  });
  cleanups.push(() => unmount(app));

  const track = clipHost.querySelector<HTMLElement>('[data-testid="overlay-scrollbar"]');
  if (!track) throw new Error('expected overlay-scrollbar to mount');
  return { column, clipHost, scroller, track };
}

describe('<OverlayScrollbar> outside-host (-right-3) placement', () => {
  it('reports at most 100% when zoom puts the last pixel beyond the rounded range', async () => {
    const root = document.documentElement;
    const previous = root.style.zoom;
    onTestFinished(() => { root.style.zoom = previous; });
    root.style.zoom = '1.25';
    const { scroller, track } = mountOutsidePlacementScrollbar();
    scroller.style.height = '100px';
    (scroller.firstElementChild as HTMLElement).style.height = '102px';
    scroller.scrollTo({ top: scroller.scrollHeight, behavior: 'instant' });
    await waitFor(() => track.dataset.shown === 'true', 'scroll exposes the thumb');
    expect(track.getAttribute('aria-valuenow')).toBe('100');
  });

  it.each(['thumb', 'track'])('keeps a %s press on its original side when a prepend settles', async (part) => {
    const layout = createMeasuredScrollLayout((el, delta) => { el.scrollTop += delta; });
    const { scroller, track } = mountOutsidePlacementScrollbar(layout.settle);
    const box = scroller.firstElementChild as HTMLElement;
    onTestFinished(layout.attach(scroller));
    layout.place(scroller.scrollTop);
    scroller.scrollTop = 120;
    await waitFor(() => track.dataset.shown === 'true', 'scroll exposes the thumb');
    const thumb = track.querySelector<HTMLElement>('[data-testid="overlay-scrollbar-thumb"]')!;
    const rect = thumb.getBoundingClientRect();
    // More content has loaded above. The visible range is still the old
    // one until the press returns the held distance to the scroller.
    layout.handleScroll(scroller.scrollTop);
    box.style.height = '1600px';
    layout.shift(box, scroller.scrollTop, 800);
    expect(scroller.scrollHeight).toBe(800);
    const y = part === 'thumb' ? rect.top + rect.height / 2 : rect.bottom + 5;
    const capture = vi.fn();
    track.setPointerCapture = capture;
    const press = { bubbles: true, cancelable: true, pointerId: 1, clientY: y };
    track.dispatchEvent(new PointerEvent('pointerdown', press));
    expect(scroller.scrollHeight).toBe(1600);
    expect(scroller.scrollTop).toBe(part === 'thumb' ? 920 : 1080);
    if (part === 'thumb') {
      expect(capture).toHaveBeenCalledWith(1);
      track.dispatchEvent(new PointerEvent('pointermove', { ...press, clientY: y + 5 }));
      expect(scroller.scrollTop).toBeGreaterThan(920);
      track.dispatchEvent(new PointerEvent('pointerup', press));
    } else {
      expect(capture).not.toHaveBeenCalled();
    }
  });

  it('hover-reveals, intercepts wheel, drags thumb, pages track, and refreshes bounds after layout shift', async () => {
    const { column, clipHost, scroller, track } = mountOutsidePlacementScrollbar();

    await tick();
    expect(track.dataset.visible).toBe('true');
    // Track hangs strictly outside its immediate parent (`clipHost`).
    const clipRect = clipHost.getBoundingClientRect();
    const initialTrackRect = track.getBoundingClientRect();
    expect(initialTrackRect.left).toBeGreaterThan(clipRect.right);

    // Wait for idle fade-out so the track drops to visibility: hidden.
    await waitFor(
      () => track.dataset.shown === 'false' && getComputedStyle(track).visibility === 'hidden',
      'nested scrollbar must fade to visibility: hidden while idle',
    );

    // 1. Hover-reveal over the `-right-3` strip outside `clipHost` via pointermove
    //    on the enclosing padded column.
    const stripX = initialTrackRect.left + initialTrackRect.width / 2;
    const stripY = initialTrackRect.top + initialTrackRect.height / 2;
    column.dispatchEvent(new PointerEvent('pointerenter', { bubbles: true, pointerType: 'mouse', clientX: stripX, clientY: stripY }));
    column.dispatchEvent(new PointerEvent('pointermove', { bubbles: true, pointerType: 'mouse', clientX: stripX, clientY: stripY }));

    await waitFor(
      () => track.dataset.shown === 'true' && getComputedStyle(track).visibility === 'visible',
      'moving pointer over -right-3 strip must reveal the scrollbar',
    );

    // 2. Wheel over the revealed `-right-3` strip scrolls the nested scroller
    //    and stops propagation so the outer column never receives it.
    let leakedWheel = false;
    column.addEventListener('wheel', () => {
      leakedWheel = true;
    });
    const wheel = new WheelEvent('wheel', {
      bubbles: true,
      cancelable: true,
      deltaY: 120,
      deltaMode: WheelEvent.DOM_DELTA_PIXEL,
    });
    track.dispatchEvent(wheel);
    expect(wheel.defaultPrevented).toBe(true);
    expect(leakedWheel).toBe(false);
    expect(scroller.scrollTop).toBeGreaterThan(0);

    // 3. Pointer drag on the thumb moves the scroller. Wait a frame so the
    //    thumb transform reflects the post-wheel scrollTop, and stub pointer
    //    capture for synthetic PointerEvents in real Chromium.
    await new Promise((resolve) => requestAnimationFrame(resolve));
    let capturedId: number | null = null;
    track.setPointerCapture = (id: number) => { capturedId = id; };
    track.hasPointerCapture = (id: number) => capturedId === id;
    track.releasePointerCapture = (id: number) => { if (capturedId === id) capturedId = null; };
    const thumb = track.querySelector<HTMLElement>('[data-testid="overlay-scrollbar-thumb"]');
    if (!thumb) throw new Error('expected overlay-scrollbar-thumb');
    const thumbRect = thumb.getBoundingClientRect();
    const startTop = scroller.scrollTop;
    const dragStartY = thumbRect.top + thumbRect.height / 2;
    track.dispatchEvent(new PointerEvent('pointerdown', {
      bubbles: true,
      cancelable: true,
      button: 0,
      pointerId: 1,
      clientX: stripX,
      clientY: dragStartY,
    }));
    track.dispatchEvent(new PointerEvent('pointermove', {
      bubbles: true,
      pointerId: 1,
      clientX: stripX,
      clientY: dragStartY + 40,
    }));
    track.dispatchEvent(new PointerEvent('pointerup', {
      bubbles: true,
      pointerId: 1,
      clientX: stripX,
      clientY: dragStartY + 40,
    }));
    expect(scroller.scrollTop).toBeGreaterThan(startTop);

    // 4. Track click away from the thumb pages back toward the top.
    const beforePage = scroller.scrollTop;
    track.dispatchEvent(new PointerEvent('pointerdown', {
      bubbles: true,
      cancelable: true,
      button: 0,
      pointerId: 2,
      clientX: stripX,
      clientY: initialTrackRect.top + 2,
    }));
    expect(scroller.scrollTop).toBeLessThan(beforePage);

    // 5. After idle fade-out AND a horizontal layout shift (e.g. sidebar toggle),
    //    prime cachedRect BEFORE shifting so the 250ms stale-rect refresh is
    //    actually exercised, then verify hovering the shifted `-right-3` strip reveals.
    await waitFor(
      () => track.dataset.shown === 'false' && getComputedStyle(track).visibility === 'hidden',
      'nested scrollbar must return to visibility: hidden after activity ends',
    );
    // Drive the clock nowMs() reads from a fake Date so the hover-rect cache
    // age is deterministic while the fade timers and waitFor frames stay real.
    vi.useFakeTimers({ toFake: ['Date'] });
    const now = vi.spyOn(performance, 'now').mockImplementation(() => Date.now());
    const restoreClock = (): void => {
      now.mockRestore();
      vi.useRealTimers();
    };
    onTestFinished(restoreClock);
    // Prime cachedRect with a pointermove outside the reveal zone before the shift.
    column.dispatchEvent(new PointerEvent('pointermove', {
      bubbles: true,
      pointerType: 'mouse',
      clientX: clipRect.left + 10,
      clientY: stripY,
    }));
    expect(track.dataset.shown).toBe('false');

    column.style.marginLeft = '80px';
    const shiftedRect = track.getBoundingClientRect();
    expect(shiftedRect.left).toBeGreaterThan(initialTrackRect.left + 60);
    // Step past the 250ms cache TTL so the next pointermove refreshes cachedRect.
    vi.advanceTimersByTime(280);
    column.dispatchEvent(new PointerEvent('pointermove', {
      bubbles: true,
      pointerType: 'mouse',
      clientX: shiftedRect.left + shiftedRect.width / 2,
      clientY: shiftedRect.top + shiftedRect.height / 2,
    }));
    restoreClock();
    await waitFor(
      () => track.dataset.shown === 'true' && getComputedStyle(track).visibility === 'visible',
      'shifted -right-3 strip must reveal after cached rect refreshes',
    );
  });
});
