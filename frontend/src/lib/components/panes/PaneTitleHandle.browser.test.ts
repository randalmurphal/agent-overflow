import { afterEach, describe, expect, it } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import '../../../app.css';
import PaneTitleHandle from './PaneTitleHandle.svelte';
import { buildPane, makeThread } from '../../../test/helpers/chat';
import { waitFor } from '../../../test/helpers/browserFrames';

const cleanups: Array<() => void> = [];

afterEach(() => {
  while (cleanups.length > 0) cleanups.pop()?.();
  document.body.innerHTML = '';
});

describe('<PaneTitleHandle> overflow fade in real browser', () => {
  it('measures overflow under overflow:clip, enables horizontal scrolling when long, and returns to clip when widened', async () => {
    const host = document.createElement('div');
    host.style.width = '120px';
    host.style.display = 'flex';
    document.body.appendChild(host);

    const pane = await buildPane(
      makeThread({
        id: 'long-title-thread',
        title: 'An intentionally very long thread title that overflows a narrow compact header',
      }),
      [],
      'main',
    );

    const app = mount(PaneTitleHandle, {
      target: host,
      props: { pane, fade: true },
    });
    cleanups.push(() => unmount(app));
    flushSync();

    const scroller = await waitFor(
      () => host.querySelector<HTMLElement>('.pane-title-fade') !== null,
      'expected .pane-title-fade wrapper',
    ).then(() => host.querySelector<HTMLElement>('.pane-title-fade')!);

    // Even though the resting style is `overflow: clip`, real layout reports
    // `scrollWidth > clientWidth`, so `data-title-fade` flips on and enables
    // horizontal scrolling and overscroll containment.
    await waitFor(
      () => scroller.hasAttribute('data-title-fade'),
      'overflowing fade-mode title must enable data-title-fade',
    );
    expect(getComputedStyle(scroller).overflowX).toBe('auto');
    expect(getComputedStyle(scroller).overscrollBehaviorX).toBe('contain');
    expect(scroller.scrollWidth).toBeGreaterThan(scroller.clientWidth);

    scroller.scrollLeft = 40;
    expect(scroller.scrollLeft).toBeGreaterThan(0);

    // Widening the host so the title fits drops `data-title-fade` back to `overflow: clip`.
    host.style.width = '900px';
    await waitFor(
      () => !scroller.hasAttribute('data-title-fade'),
      'fitting fade-mode title must clear data-title-fade',
    );
    expect(getComputedStyle(scroller).overflowX).toBe('clip');
    expect(getComputedStyle(scroller).overscrollBehaviorX).toBe('auto');
  });
});
