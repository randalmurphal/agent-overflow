import { render, waitFor } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';
import type { Component } from 'svelte';
import LazyOverlayComponent, { OVERLAY_UNMOUNT_DELAY_MS } from './LazyOverlay.svelte';
import CountBadge from './CountBadge.svelte';

type BadgeProps = { count: number; tone: 'warning' | 'accent'; testId: string };
type Load = () => Promise<{ default: Component<BadgeProps> }>;
const badge = CountBadge as unknown as Component<BadgeProps>;
// `render` cannot infer the generic, so pin it to the badge's props.
const LazyOverlay = LazyOverlayComponent as unknown as Component<OverlayProps>;

type OverlayProps = { load: Load; active: boolean; props: BadgeProps; keepMounted?: boolean };

function props(active: boolean, load: Load, count = 3, keepMounted?: boolean): OverlayProps {
  return { load, active, props: { count, tone: 'accent', testId: 'overlay' }, ...(keepMounted ? { keepMounted } : {}) };
}

// The component has a prop named `props`, so `rerender` takes the
// `{ props: ... }` form, which its types read as the `props` prop.
function rerender(view: { rerender: (options: never) => Promise<void> }, next: OverlayProps): Promise<void> {
  return view.rerender({ props: next } as never);
}

describe('<LazyOverlay>', () => {
  it('loads once on first active, stays mounted across the exit transition window, unmounts after, and remounts synchronously', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      const load = vi.fn(async () => ({ default: badge }));
      const view = render(LazyOverlay, { props: props(false, load) });
      await Promise.resolve();
      expect(load).not.toHaveBeenCalled();
      expect(view.queryByTestId('overlay')).toBeNull();

      await rerender(view, props(true, load));
      await waitFor(() => expect(view.getByTestId('overlay').textContent).toBe('3'));
      const firstMount = view.getByTestId('overlay');

      // Closing keeps the overlay mounted while its exit transition plays.
      await rerender(view, props(false, load, 4));
      expect(view.getByTestId('overlay')).toBe(firstMount);
      expect(firstMount.textContent).toBe('4');

      // Reopening before the exit delay cancels unmount and preserves the live node.
      await vi.advanceTimersByTimeAsync(OVERLAY_UNMOUNT_DELAY_MS - 10);
      expect(view.getByTestId('overlay')).toBe(firstMount);
      await rerender(view, props(true, load, 5));
      await vi.advanceTimersByTimeAsync(OVERLAY_UNMOUNT_DELAY_MS * 2);
      expect(view.getByTestId('overlay')).toBe(firstMount);

      // Closing and letting the exit transition window elapse unmounts the overlay.
      await rerender(view, props(false, load, 6));
      await vi.advanceTimersByTimeAsync(OVERLAY_UNMOUNT_DELAY_MS);
      expect(view.queryByTestId('overlay')).toBeNull();

      // Reopening mounts synchronously from the cached module without calling load() again.
      await rerender(view, props(true, load, 7));
      expect(view.getByTestId('overlay').textContent).toBe('7');
      expect(load).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('keeps the overlay mounted while inactive when keepMounted is set', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      const load = vi.fn(async () => ({ default: badge }));
      const view = render(LazyOverlay, { props: props(true, load, 3, true) });
      await waitFor(() => expect(view.getByTestId('overlay').textContent).toBe('3'));
      const overlay = view.getByTestId('overlay');

      await rerender(view, props(false, load, 4, true));
      await vi.advanceTimersByTimeAsync(OVERLAY_UNMOUNT_DELAY_MS * 4);
      expect(view.getByTestId('overlay')).toBe(overlay);
      expect(overlay.textContent).toBe('4');
      expect(load).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('shows the load failure and does not retry it', async () => {
    const load = vi.fn(async (): Promise<{ default: Component<BadgeProps> }> => {
      throw new Error('chunk missing');
    });
    const view = render(LazyOverlay, { props: props(true, load) });
    await waitFor(() =>
      expect(view.getByTestId('lazy-overlay-load-error').textContent).toContain('chunk missing'),
    );
    await rerender(view, props(false, load));
    await rerender(view, props(true, load));
    expect(load).toHaveBeenCalledTimes(1);
    expect(view.queryByTestId('overlay')).toBeNull();
  });
});
