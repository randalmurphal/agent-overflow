import { expect, it, onTestFinished, vi } from 'vitest';
import { flushSync, tick } from 'svelte';
import { createThreadPaneScroll } from './threadPaneScroll.svelte';
import { stubScrollController } from '../../test/helpers/chat';

function fixture() {
  return createThreadPaneScroll({
    getLoading: () => false,
    getSwitchGeneration: () => 1,
    getItemCount: () => 10,
    stampLiveContent: () => {},
  });
}

it('arms a burst before the flush without scheduling a frame or a timer', async () => {
  vi.useFakeTimers({ toFake: ['requestAnimationFrame', 'cancelAnimationFrame', 'setTimeout', 'clearTimeout'] });
  onTestFinished(() => { vi.useRealTimers(); });
  const scroll = fixture();
  const mark = vi.fn();
  const controller = stubScrollController({ markStructuralContentPending: mark });
  scroll.attach(controller);
  for (let i = 0; i < 500; i++) scroll.armLiveContentAppendSpring();
  expect(mark).toHaveBeenCalledTimes(500);
  await tick();
  expect(vi.getTimerCount()).toBe(0);
  scroll.detach(controller);
});

it('registration does not subscribe a mounting effect to the controller slot it writes', () => {
  const scroll = fixture();
  let runs = 0;
  const dispose = $effect.root(() => {
    $effect(() => {
      runs += 1;
      scroll.attach(stubScrollController());
    });
  });
  try {
    flushSync();
    expect(runs).toBe(1);
    const controller = stubScrollController();
    scroll.attach(controller);
    flushSync();
    expect(runs).toBe(1);
    scroll.detach(controller);
  } finally {
    dispose();
  }
});
