import { expect, it } from 'vitest';
import { createUseStickToBottomController } from './index.svelte';
import { connectTestList } from '../../../test/helpers/scrollGeometry';
import { raf, waitFor } from '../../../test/helpers/browserFrames';

it('a viewport-only delivery cannot snap a sent message’s glide to the bottom', async () => {
  const scroller = document.createElement('div');
  scroller.style.cssText = 'position:fixed;width:400px;height:600px;overflow:auto;overflow-anchor:none;box-sizing:border-box';
  const content = document.createElement('div');
  content.style.height = '1000px';
  scroller.appendChild(content);
  document.body.appendChild(scroller);
  const controller = createUseStickToBottomController();
  const publish = connectTestList(controller);
  const deliver = (height: number, viewportHeight: number) => publish({
    height, viewportHeight, width: 400, windowMeasured: true, maxFirstMeasureCorrectionPx: 0,
  });
  try {
    controller.attach(scroller, 'virtualizer');
    deliver(1000, 600);
    controller.skipWarmup();
    expect(scroller.scrollTop).toBe(400);
    controller.markStructuralContentPending();
    content.style.height = '1272px';
    deliver(1272, 600);
    await waitFor(() => scroller.scrollTop > 400, 'send motion to start');
    const before = scroller.scrollTop;
    scroller.style.paddingBottom = '205px';
    deliver(1272, 395);
    expect(scroller.scrollTop, 'the viewport delivery must preserve the glide').toBe(before);
    controller.observe('composer-geometry');
    expect(scroller.scrollTop).toBe(before);
    await raf();
    expect(scroller.scrollTop - before).toBeLessThan(30);
    await waitFor(() => Math.abs(scroller.scrollHeight - scroller.clientHeight - scroller.scrollTop) <= 1,
      'the send glide to arrive');
  } finally {
    controller.detach();
    scroller.remove();
  }
});

it('a prepared replacement follows through the send spring from an escaped reader position', async () => {
  const scroller = document.createElement('div');
  scroller.style.cssText = 'position:fixed;width:400px;height:600px;overflow:auto;overflow-anchor:none';
  const content = document.createElement('div');
  content.style.height = '3000px';
  scroller.appendChild(content);
  document.body.appendChild(scroller);
  const controller = createUseStickToBottomController();
  const publish = connectTestList(controller);
  const deliver = (height: number) => publish({ height, viewportHeight: 600, width: 400, windowMeasured: true, maxFirstMeasureCorrectionPx: 0 });
  try {
    controller.attach(scroller, 'virtualizer');
    deliver(3000); controller.skipWarmup();
    controller.stopFollowing();
    scroller.scrollTop = 400;
    await raf();
    controller.followReplacement();
    controller.markStructuralContentPending();
    content.style.height = '1400px';
    deliver(1400);
    expect(scroller.scrollTop, 'publishing the replacement does not snap to the new tail').toBe(400);
    await waitFor(() => scroller.scrollTop > 400, 'replacement motion starts');
    expect(scroller.scrollTop).toBeLessThan(800);
    await waitFor(() => Math.abs(scroller.scrollTop - 800) <= 1, 'replacement settles at the new tail');
  } finally { controller.detach(); scroller.remove(); }
});
