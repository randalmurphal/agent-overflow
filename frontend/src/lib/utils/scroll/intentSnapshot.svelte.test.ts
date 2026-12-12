import { flushSync } from 'svelte';
import { expect, it } from 'vitest';
import { createUseStickToBottomController, type ScrollOwner } from './index.svelte';

it('publishes ownership changes and reads the live owner during teardown', () => {
  const controller = createUseStickToBottomController();
  const rendered: ScrollOwner[] = [];
  const retired: ScrollOwner[] = [];
  const dispose = $effect.root(() => {
    $effect(() => {
      rendered.push(controller.owner);
      return () => retired.push(controller.owner);
    });
  });
  try {
    flushSync();
    controller.beginRestore();
    flushSync();
    controller.stopFollowing();
    flushSync();
    controller.followReplacement();
    flushSync();
    controller.followReplacement();
    flushSync();
    expect(rendered).toEqual(['following', 'restoring', 'reading', 'following']);
    expect(retired).toEqual(['restoring', 'reading', 'following']);

    controller.stopFollowing();
    dispose(); // Destroy in the same batch as the input event.
    expect(retired.at(-1)).toBe('reading');
  } finally {
    dispose();
    controller.detach();
  }
});

it('releasing a layout pause during teardown leaves another pause intact', () => {
  const controller = createUseStickToBottomController();
  const dispose = $effect.root(() => {
    $effect(() => {
      const release = controller.pauseAutoScroll();
      return release;
    });
  });
  flushSync();
  const release = controller.pauseAutoScroll();
  dispose();
  expect(controller.isSticky).toBe(false);
  release();
  expect(controller.isSticky).toBe(true);
  controller.detach();
});
