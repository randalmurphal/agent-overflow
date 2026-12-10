import { render, waitFor } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';
import type { Component } from 'svelte';
import LazyOverlayComponent from './LazyOverlay.svelte';
import CountBadge from './CountBadge.svelte';

type BadgeProps = { count: number; tone: 'warning' | 'accent'; testId: string };
type Load = () => Promise<{ default: Component<BadgeProps> }>;
const badge = CountBadge as unknown as Component<BadgeProps>;
// `render` cannot infer the generic, so pin it to the badge's props.
const LazyOverlay = LazyOverlayComponent as unknown as Component<OverlayProps>;

type OverlayProps = { load: Load; active: boolean; props: BadgeProps };

function props(active: boolean, load: Load, count = 3): OverlayProps {
  return { load, active, props: { count, tone: 'accent', testId: 'overlay' } };
}

// The component has a prop named `props`, so `rerender` takes the
// `{ props: ... }` form, which its types read as the `props` prop.
function rerender(view: { rerender: (options: never) => Promise<void> }, next: OverlayProps): Promise<void> {
  return view.rerender({ props: next } as never);
}

describe('<LazyOverlay>', () => {
  it('loads nothing until first active, then loads once and keeps the overlay mounted', async () => {
    const load = vi.fn(async () => ({ default: badge }));
    const view = render(LazyOverlay, { props: props(false, load) });
    await Promise.resolve();
    expect(load).not.toHaveBeenCalled();
    expect(view.queryByTestId('overlay')).toBeNull();

    await rerender(view, props(true, load));
    await waitFor(() => expect(view.getByTestId('overlay').textContent).toBe('3'));
    const overlay = view.getByTestId('overlay');

    await rerender(view, props(false, load, 4));
    expect(view.getByTestId('overlay')).toBe(overlay);
    expect(overlay.textContent).toBe('4');
    await rerender(view, props(true, load, 5));
    expect(view.getByTestId('overlay')).toBe(overlay);
    expect(load).toHaveBeenCalledTimes(1);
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
