import { afterEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { render } from '@testing-library/svelte';
import { __resetBackgroundTaskOutputForTest } from '../../stores/backgroundTaskOutput.svelte';
import { resetBindingMocks, setBindingMock } from '../../../test/mocks/bindings-app';
import BackgroundTaskLiveTail from './BackgroundTaskLiveTail.svelte';

afterEach(() => {
  __resetBackgroundTaskOutputForTest();
  resetBindingMocks();
});

describe('background task live tail', () => {
  it('paints its first frame with output at the newest line', async () => {
    const data = Array.from({ length: 200 }, (_, i) => `line ${i}`).join('\n') + '\n';
    setBindingMock('WatchBackgroundTaskOutput', async () => ({
      watchId: 'w-1', seq: 0, data, truncated: false, size: data.length, ended: false,
    }));
    setBindingMock('UnwatchBackgroundTaskOutput', async () => {});
    const view = render(BackgroundTaskLiveTail, { props: { threadId: 'thread-1', launchId: 'L1' } });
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
    view.unmount();
  });
});
