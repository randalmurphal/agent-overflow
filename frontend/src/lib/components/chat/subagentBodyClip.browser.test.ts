import { describe, expect, it, onTestFinished } from 'vitest';
import '../../../app.css';
import type { PaneScrollController } from '../../stores/threadPaneShared';
import { fireEvent, render } from '@testing-library/svelte';
import { LIVE_CONTENT_ACTIVE_HOLD_MS } from '../../utils/liveContentActivity';
import { raf, waitFor } from '../../../test/helpers/browserFrames';
import { captureResizeObserverLoopErrors } from '../../../test/helpers/resizeObserverLoopErrors';
import SubagentBodyClipHarness from './SubagentBodyClipHarness.svelte';

function distanceFromBottom(element: HTMLElement): number {
  return element.scrollHeight - element.clientHeight - element.scrollTop;
}

function firstVisibleRow(clip: HTMLElement): { text: string; top: number } {
  const clipTop = clip.getBoundingClientRect().top;
  for (const row of clip.querySelectorAll<HTMLElement>('[data-testid="clip-row"]')) {
    const rect = row.getBoundingClientRect();
    if (rect.bottom > clipTop + 1) return { text: row.textContent ?? '', top: rect.top };
  }
  throw new Error('no visible clip row');
}

describe('subagent body clip', () => {
  it('caps and virtualizes a long digest, then follows appended work at the bottom', async () => {
    const resizeObserverErrors = captureResizeObserverLoopErrors();
    onTestFinished(resizeObserverErrors.stop);
    const holder: { controller: PaneScrollController | null } = { controller: null };
    const { getByTestId, container } = render(SubagentBodyClipHarness, {
      props: { onController: value => { holder.controller = value; } },
    });
    const clip = getByTestId('subagent-group-scroll');

    await waitFor(
      () => clip.scrollHeight > clip.clientHeight && clip.clientHeight > 0,
      'subagent digest to become scrollable',
    );
    await waitFor(
      () => Math.abs(distanceFromBottom(clip)) <= 2,
      'subagent digest initial bottom',
    );

    expect(clip.clientHeight).toBeLessThanOrEqual(Math.min(window.innerHeight / 2, 320) + 1);
    expect(container.querySelectorAll('[data-testid="clip-row"]').length).toBeLessThan(180);

    await fireEvent.click(getByTestId('append-row'));
    for (let i = 0; i < 4; i += 1) await raf();
    await waitFor(
      () => Math.abs(distanceFromBottom(clip)) <= 2,
      'subagent digest appended bottom',
    );
    expect(container.textContent).toContain('Read row 180');

    // Start from a warm list after a silent interval, with the agent
    // still running. Follow a new row, then let the clip go quiet again.
    await new Promise(resolve => setTimeout(resolve, LIVE_CONTENT_ACTIVE_HOLD_MS));
    await fireEvent.click(getByTestId('append-row'));
    await waitFor(() => holder.controller?.autoScrollInFlight() === true, 'gliding after silence');
    await waitFor(() => holder.controller?.autoScrollInFlight() === false, 'idle while the agent waits');
    expect(Math.abs(distanceFromBottom(clip))).toBeLessThanOrEqual(2);
    expect(container.textContent).toContain('Read row 181');
    expect(resizeObserverErrors.messages).toEqual([]);
  });

  it('paints its first frame at its newest activity, under its height cap', async () => {
    const { getByTestId } = render(SubagentBodyClipHarness);
    const clip = getByTestId('subagent-group-scroll');
    // The observer's first delivery runs after layout, just before the
    // first paint of the mounted clip.
    const firstPaint = await new Promise<{ capped: boolean; distance: number; tailVisible: boolean }>((resolve) => {
      const observer = new ResizeObserver(() => {
        observer.disconnect();
        const viewport = clip.getBoundingClientRect();
        const tail = clip.querySelector('[data-item-id="clip-row-179"]')?.getBoundingClientRect();
        resolve({
          capped: clip.scrollHeight > clip.clientHeight,
          distance: distanceFromBottom(clip),
          tailVisible: !!tail && tail.bottom > viewport.top && tail.top < viewport.bottom,
        });
      });
      observer.observe(clip);
    });
    expect(firstPaint.capped).toBe(true);
    expect(firstPaint.tailVisible).toBe(true);
    expect(Math.abs(firstPaint.distance)).toBeLessThanOrEqual(2);
  });

  it('hands wheel control to the reader and resumes follow only after returning to bottom', async () => {
    const resizeObserverErrors = captureResizeObserverLoopErrors();
    onTestFinished(resizeObserverErrors.stop);
    const holder: { controller: PaneScrollController | null } = { controller: null };
    const { getByTestId, unmount } = render(SubagentBodyClipHarness, { props: { onController: value => { holder.controller = value; } } });
    const clip = getByTestId('subagent-group-scroll');
    await waitFor(
      () =>
        clip.scrollHeight > clip.clientHeight &&
        Math.abs(distanceFromBottom(clip)) <= 2 &&
        getByTestId('overlay-scrollbar').dataset.visible === 'true',
      'scrollable bottom-following digest',
    );
    for (let i = 0; i < 4; i += 1) await raf();

    const bar = getByTestId('overlay-scrollbar');
    await fireEvent.pointerDown(bar, {
      button: 0,
      clientY: bar.getBoundingClientRect().top + 2,
      pointerId: 1,
    });
    await raf();
    await waitFor(() => distanceFromBottom(clip) > 200, 'reader scroll escape');
    await raf();
    await raf();
    const readingRow = firstVisibleRow(clip);
    const retainedIds = holder.controller?.visibleTimelineItemIds?.();
    expect(retainedIds?.size).toBeGreaterThan(0);
    const firstId = [...retainedIds!][0];
    expect(holder.controller?.canPreserveTimelineWindow?.(id => id !== firstId)).toBe(false);

    await fireEvent.click(getByTestId('append-row'));
    for (let i = 0; i < 8; i += 1) await raf();
    const retainedRow = firstVisibleRow(clip);
    expect(retainedRow.text).toBe(readingRow.text);
    expect(distanceFromBottom(clip)).toBeGreaterThan(200);

    await fireEvent.wheel(bar, { deltaY: 9_000, deltaMode: 0 });
    await waitFor(() => Math.abs(distanceFromBottom(clip)) <= 2, 'bottom re-arm');
    await fireEvent.click(getByTestId('append-row'));
    await waitFor(
      () => Math.abs(distanceFromBottom(clip)) <= 2,
      'bottom follow after reader returns',
    );
    expect(holder.controller?.visibleTimelineItemIds?.()).toBeNull();
    expect(holder.controller?.canPreserveTimelineWindow?.(() => false)).toBe(true);
    unmount();
    expect(holder.controller).toBeNull();
    expect(resizeObserverErrors.messages).toEqual([]);
  });
});
