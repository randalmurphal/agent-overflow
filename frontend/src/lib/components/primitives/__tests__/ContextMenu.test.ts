// Point and viewport geometry are covered in ContextMenu.browser.test.ts.

import { afterEach, describe, expect, it, vi } from 'vitest';
import { render, fireEvent } from '@testing-library/svelte';
import Harness from './ContextMenuHarness.svelte';
import { setCompactLayoutForTest } from '../../../stores/layoutMode.svelte';

afterEach(() => {
  setCompactLayoutForTest(false);
});

// The menu mounts on the body, so it is looked up in the document.
function surface(): HTMLElement {
  const el = document.querySelector<HTMLElement>('[data-context-menu]');
  if (!el) throw new Error('context menu not rendered');
  return el;
}

describe('<ContextMenu>', () => {
  it('mounts on the body, outside its owner, and leaves with its owner', () => {
    // An owner inside a stacking context (a pane section) would cap the
    // menu's z-index, so a neighboring pane painted over it.
    const { container, unmount } = render(Harness);
    const el = surface();
    expect(el.parentElement).toBe(document.body);
    expect(container.contains(el)).toBe(false);
    unmount();
    expect(document.querySelector('[data-context-menu]')).toBeNull();
  });

  it('dismisses on an outside pointerdown once, with no second dismissal from the compatibility mousedown', async () => {
    const onDismiss = vi.fn();
    render(Harness, { props: { x: 40, y: 60, onDismiss } });
    await fireEvent.pointerDown(document.body, { pointerType: 'touch' });
    expect(onDismiss).toHaveBeenCalledTimes(1);
    await fireEvent.mouseDown(document.body);
    expect(onDismiss).toHaveBeenCalledTimes(1);
  });

  it('dismisses on an outside mousedown and on Escape, in both layouts', async () => {
    for (const compact of [false, true]) {
      setCompactLayoutForTest(compact);
      const onDismiss = vi.fn();
      const { getByText, unmount } = render(Harness, { props: { onDismiss } });
      await fireEvent.mouseDown(getByText('Apple'));
      expect(onDismiss).not.toHaveBeenCalled();
      await fireEvent.mouseDown(document.body);
      expect(onDismiss).toHaveBeenCalledTimes(1);
      await fireEvent.keyDown(surface(), { key: 'Escape' });
      expect(onDismiss).toHaveBeenCalledTimes(2);
      unmount();
    }
  });

  it('claims Escape so a hardware back press that closed the menu is reported as absorbed', () => {
    const onDismiss = vi.fn();
    render(Harness, { props: { onDismiss } });
    // Dispatched at the body, which is where focus sits after a long press
    // on a non-focusable row, and which is where `native/lifecycle.ts` sends
    // its synthetic Escape; the answer it reads is `defaultPrevented`.
    const event = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    let reachedWindow = false;
    const atWindow = () => {
      reachedWindow = true;
    };
    window.addEventListener('keydown', atWindow);
    try {
      document.body.dispatchEvent(event);
    } finally {
      window.removeEventListener('keydown', atWindow);
    }
    expect(onDismiss).toHaveBeenCalledTimes(1);
    expect(event.defaultPrevented).toBe(true);
    expect(reachedWindow).toBe(false);
  });
});
