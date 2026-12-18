// The toolbar's density in a real engine: the rung on screen follows the
// layout the browser paints, not a width that existed only between frames.
import { expect, it } from 'vitest';
import { render } from '@testing-library/svelte';
import '../../../../app.css';
import ComposerToolbar from './ComposerToolbar.svelte';
import { createThreadPane } from '../../../stores/thread.svelte';
import { setCompactLayoutForTest } from '../../../stores/layoutMode.svelte';
import { setBindingMock } from '../../../../test/mocks/bindings-app';
import { modelCatalog } from '../../../../test/helpers/modelCatalog';
import { makeThread } from '../../../../test/helpers/chat';
import { raf } from '../../../../test/helpers/browserFrames';
import { captureResizeObserverLoopErrors } from '../../../../test/helpers/resizeObserverLoopErrors';

const WIDE_PX = 880;
const NARROW_PX = 120;

async function frames(count: number): Promise<void> {
  for (let i = 0; i < count; i += 1) await raf();
}

// Resolves in the first task after the next frame's layout, resize
// observations and paint. Code after it runs between two frames, so a
// style it writes is first laid out by the frame that follows.
function afterFrame(): Promise<void> {
  return new Promise<void>((resolve) => {
    requestAnimationFrame(() => {
      const channel = new MessageChannel();
      channel.port1.onmessage = () => resolve();
      channel.port2.postMessage(null);
    });
  });
}

function mountToolbar(widthPx: number) {
  setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
  const target = document.createElement('div');
  target.style.width = `${widthPx}px`;
  document.body.append(target);
  const pane = createThreadPane();
  pane.replaceThread(makeThread({ provider: 'claude', mode: 'chat', runtimeMode: 'full-access' }));
  const view = render(ComposerToolbar, {
    target,
    props: { pane, canSend: false, isTurnActive: false, onSend: () => {}, onInterrupt: () => {} },
  });
  return { target, toolbar: view.getByTestId('composer-toolbar') };
}

it('expands again when a narrow width existed only between two painted wide frames', async () => {
  const { target, toolbar } = mountToolbar(NARROW_PX);
  const errors = captureResizeObserverLoopErrors();
  const painted: number[] = [];
  const observer = new ResizeObserver(([entry]) => painted.push(Math.round(entry.contentRect.width)));
  try {
    await frames(4);
    const dense = toolbar.dataset.density;
    expect(dense).not.toBe('full');

    observer.observe(toolbar);
    await afterFrame();
    painted.length = 0;

    // Frame A paints the toolbar wide. Its density still shows the narrow
    // rung: the new one lands in frame B.
    target.style.width = `${WIDE_PX}px`;
    await afterFrame();
    expect(painted.length, 'frame A reported the wide toolbar').toBe(1);
    expect(painted[0]).toBeGreaterThan(NARROW_PX);
    expect(toolbar).toHaveAttribute('data-density', dense);

    // Before frame B the toolbar is narrow; a frame callback registered
    // after every callback frame A requested widens it again, so frame B
    // paints the same width. The new density can change its height.
    target.style.width = `${NARROW_PX}px`;
    requestAnimationFrame(() => {
      target.style.width = `${WIDE_PX}px`;
    });
    await afterFrame();
    expect(new Set(painted), 'the narrow width was never painted').toEqual(new Set([WIDE_PX]));

    await frames(4);
    expect(errors.messages).toEqual([]);
    expect(toolbar.clientWidth).toBe(WIDE_PX);
    expect(toolbar).toHaveAttribute('data-density', 'full');
  } finally {
    observer.disconnect();
    errors.stop();
    target.remove();
  }
});

it('holds the roomiest rung through a narrow width no frame painted', async () => {
  const { target, toolbar } = mountToolbar(WIDE_PX);
  try {
    await frames(4);
    expect(toolbar).toHaveAttribute('data-density', 'full');

    const seen: string[] = [];
    const attributes = new MutationObserver(() => seen.push(toolbar.dataset.density ?? ''));
    attributes.observe(toolbar, { attributes: true, attributeFilter: ['data-density'] });

    // Frame A paints a width change, so a measurement is due in frame B.
    await afterFrame();
    target.style.width = `${WIDE_PX - 40}px`;
    await afterFrame();
    target.style.width = `${NARROW_PX}px`;
    requestAnimationFrame(() => {
      target.style.width = `${WIDE_PX - 40}px`;
    });
    await afterFrame();
    await frames(4);
    attributes.disconnect();
    expect(seen.filter((density) => density !== 'full')).toEqual([]);
    expect(toolbar).toHaveAttribute('data-density', 'full');
  } finally {
    target.remove();
  }
});

it('keeps its rung while its container has no width, and reads again when it has one', async () => {
  const { target, toolbar } = mountToolbar(WIDE_PX);
  try {
    await frames(4);
    expect(toolbar).toHaveAttribute('data-density', 'full');

    const seen: string[] = [];
    const attributes = new MutationObserver(() => seen.push(toolbar.dataset.density ?? ''));
    attributes.observe(toolbar, { attributes: true, attributeFilter: ['data-density'] });

    target.style.width = '0px';
    await frames(4);
    expect(toolbar.clientWidth).toBe(0);
    expect(seen.filter((density) => density !== 'full')).toEqual([]);

    target.style.width = `${NARROW_PX}px`;
    await frames(4);
    expect(toolbar).not.toHaveAttribute('data-density', 'full');
    target.style.width = '0px';
    await frames(4);
    target.style.width = `${WIDE_PX}px`;
    await frames(4);
    attributes.disconnect();
    expect(toolbar).toHaveAttribute('data-density', 'full');
  } finally {
    target.remove();
  }
});

it('steps down and back up while scrolled wholly left of the window', async () => {
  const { target, toolbar } = mountToolbar(NARROW_PX);
  // Supply the hidden file input that the attachment snippet renders.
  const file = document.createElement('input');
  file.type = 'file';
  file.hidden = true;
  toolbar.append(file);
  target.style.position = 'fixed';
  target.style.left = '0px';
  target.style.top = '0px';
  try {
    await frames(4);
    const narrow = toolbar.dataset.density;
    target.style.width = `${WIDE_PX}px`;
    await frames(4);
    expect(toolbar).toHaveAttribute('data-density', 'full');
    expect(narrow, 'the two widths fit different rungs').not.toBe('full');
    // Its rect is at the window origin, right of an offscreen toolbar.
    expect(file.getClientRects()).toHaveLength(0);

    // A pane scrolled off the left of the pane strip, resized there.
    target.style.left = `${-2 * WIDE_PX}px`;
    await frames(2);
    expect(toolbar.getBoundingClientRect().right).toBeLessThan(0);
    target.style.width = `${NARROW_PX}px`;
    await frames(4);
    expect(toolbar.getBoundingClientRect().right).toBeLessThan(0);
    expect(toolbar).toHaveAttribute('data-density', narrow);
    target.style.width = `${WIDE_PX}px`;
    await frames(4);
    expect(toolbar.getBoundingClientRect().right).toBeLessThan(0);
    expect(toolbar).toHaveAttribute('data-density', 'full');
  } finally {
    target.remove();
  }
});

it('keeps the provider and split Send action reachable alongside the status icons', async () => {
  setCompactLayoutForTest(true);
  const target = document.createElement('div');
  target.style.width = '286px';
  document.body.append(target);
  try {
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    const pane = createThreadPane();
    pane.replaceThread(makeThread({ provider: 'claude', mode: 'plan', runtimeMode: 'read-only', fastMode: true }));
    const view = render(ComposerToolbar, {
      target,
      props: {
        pane, canSend: true, isTurnActive: false, hasCurrentPlan: true,
        sendAction: 'send-comments', planCommentCount: 12, sendLabel: 'Send comments',
        onSend: () => {}, onSendWithoutPlanComments: () => {}, onInterrupt: () => {},
      },
    });
    await frames(4);
    const toolbar = view.getByTestId('composer-toolbar');
    expect(toolbar.scrollWidth).toBeLessThanOrEqual(toolbar.clientWidth + 1);
    expect(view.getByTestId('composer-model-menu-trigger').clientWidth).toBeGreaterThanOrEqual(32);
    for (const control of toolbar.querySelectorAll('button')) {
      expect(control.getBoundingClientRect().right).toBeLessThanOrEqual(target.getBoundingClientRect().right + 1);
    }
  } finally {
    setCompactLayoutForTest(false);
    target.remove();
  }
});
