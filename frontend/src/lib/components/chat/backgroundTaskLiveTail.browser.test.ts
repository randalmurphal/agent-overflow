import { afterEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { raf } from '../../../test/helpers/browserFrames';
import { expectReaderThumb } from '../../../test/helpers/listScrollbar';
import { render } from '@testing-library/svelte';
import { resetBindingMocks, setBindingMock } from '../../../test/mocks/bindings-app';
import BackgroundTaskLiveTail from './BackgroundTaskLiveTail.svelte';

afterEach(() => {
  resetBindingMocks();
});

describe('background task live tail', () => {
  it('paints at the newest line and keeps ownership when only the output cap changes', async () => {
    const data = Array.from({ length: 200 }, (_, i) => `line ${i}`).join('\n') + '\n';
    setBindingMock('WatchBackgroundTaskOutput', async () => ({
      watchId: 'w-1', seq: 0, data, truncated: false, size: data.length, ended: false,
    }));
    setBindingMock('UnwatchBackgroundTaskOutput', async () => {});
    const view = render(BackgroundTaskLiveTail, { props: { threadId: 'thread-1', launchId: 'L1' } });
    try {
      const scroll = view.getByTestId('background-task-live-tail-scroll');
      // Each delivery runs after layout, before that frame paints.
      const painted = await new Promise<{ distance: number; scrollable: boolean }>((resolve) => {
        const observer = new ResizeObserver(() => {
          if (!scroll.textContent?.includes('line 199')) return;
          observer.disconnect();
          resolve({ distance: scroll.scrollHeight - scroll.clientHeight - scroll.scrollTop, scrollable: scroll.scrollHeight > scroll.clientHeight });
        });
        observer.observe(scroll);
        observer.observe(scroll.firstElementChild!);
      });
      expect(painted.scrollable).toBe(true);
      expect(Math.abs(painted.distance)).toBeLessThanOrEqual(2);
      // Resize after the first-paint observer has finished delivering.
      await raf();
      const contentHeight = scroll.scrollHeight;
      const viewport = scroll.clientHeight;
      scroll.style.maxHeight = `${viewport - 38}px`;
      await raf();
      await raf();
      expect(scroll.clientHeight).toBe(viewport - 38);
      expect(scroll.scrollHeight).toBe(contentHeight);
      expect(scroll.scrollHeight - scroll.clientHeight - scroll.scrollTop).toBeLessThanOrEqual(1);

      scroll.dispatchEvent(new WheelEvent('wheel', { bubbles: true, deltaY: -100 }));
      scroll.scrollTop -= 100;
      const parked = scroll.scrollTop;
      scroll.style.maxHeight = `${viewport - 62}px`;
      await raf();
      await raf();
      expect(scroll.scrollTop).toBe(parked);
      await expectReaderThumb(scroll);

      const fade = scroll.parentElement!.querySelector('.scroll-top-fade')!;
      expect(fade.classList.contains('opacity-0')).toBe(false);
      scroll.scrollTop = 0;
      await raf();
      expect(fade.classList.contains('opacity-0')).toBe(true);
    } finally {
      view.unmount();
    }
  });
});
