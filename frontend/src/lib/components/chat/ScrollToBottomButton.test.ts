import { describe, expect, it, vi } from 'vitest';
import { render, fireEvent } from '@testing-library/svelte';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import ScrollToBottomButton from './ScrollToBottomButton.svelte';

describe('<ScrollToBottomButton>', () => {
  it('does not render when visible is false', () => {
    const { queryByTestId } = render(ScrollToBottomButton, {
      props: { visible: false, onClick: () => {} },
    });
    expect(queryByTestId('scroll-to-bottom')).toBeNull();
  });

  it('invokes onClick when clicked', async () => {
    const onClick = vi.fn();
    const { getByTestId } = render(ScrollToBottomButton, {
      props: { visible: true, onClick },
    });
    await fireEvent.click(getByTestId('scroll-to-bottom'));
    expect(onClick).toHaveBeenCalledTimes(1);
  });

  it('renders a centered labeled pill on desktop', () => {
    const { getByTestId } = render(ScrollToBottomButton, {
      props: { visible: true, onClick: () => {} },
    });
    const button = getByTestId('scroll-to-bottom');
    expect(button).toHaveTextContent('Jump to bottom');
    expect(button).toHaveAccessibleName('Jump to bottom');
    expect(button.parentElement!.className).toContain('mx-auto');
  });

  it('renders a compact bottom-right icon-only circle with accessible label on mobile', () => {
    setCompactLayoutForTest(true);
    try {
      const { getByTestId } = render(ScrollToBottomButton, {
        props: { visible: true, onClick: () => {} },
      });
      const button = getByTestId('scroll-to-bottom');
      expect(button.textContent?.trim()).toBe('');
      expect(button).toHaveAccessibleName('Jump to bottom');
      expect(button.className).toContain('size-9!');
      expect(button.parentElement!.className).toContain('right-3');
      expect(button.parentElement!.className).toContain('jump-chip');
      expect(button.parentElement!.className).not.toContain('mx-auto');
    } finally {
      setCompactLayoutForTest(false);
    }
  });

  it('floats above the composer overlay (z-30 + bottom tracks --composer-jump-height with --composer-height fallback)', () => {
    const { getByTestId } = render(ScrollToBottomButton, {
      props: { visible: true, onClick: () => {} },
    });
    const button = getByTestId('scroll-to-bottom');
    const overlay = button.parentElement!;
    const style = overlay.getAttribute('style') ?? '';
    expect(style).toContain('--composer-jump-height');
    expect(style).toContain('--composer-height');
    expect(overlay.className).toContain('z-30');
    // Positioning is anchored, not a transient default.
    expect(overlay.className).not.toContain('bottom-4');
  });
});
