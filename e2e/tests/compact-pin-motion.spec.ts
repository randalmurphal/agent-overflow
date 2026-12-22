// An unpin crosses three rows and a section divider. Check interpolation in
// both mobile engines and individual row layers in Chromium.
import { test, expect, type SeedResult } from './fixtures.js';

test('a compact unpin slides the crossed rows together in the list', async ({ harness, page, browserName }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'pin-motion', repo: {},
      threads: Array.from({ length: 4 }, (_, i) => ({
        title: 'Thread ' + i,
        turns: [{ userText: 'question', items: [{ kind: 'assistant_text', summary: 'done' }] }],
      })),
    }],
  });
  const ids = seed.projects[0].threadIds;
  for (const id of ids) await harness.rpc('PinThread', id);
  await harness.rpc('SetThreadPinGroup', ids[0], 1);
  await harness.open(page);
  const selector = '[data-testid=project-thread-list] > [role=presentation]';
  const rows = page.locator(selector);
  await expect(rows).toHaveCount(4);
  await page.evaluate(async () => { await document.fonts.ready; });
  await expect.poll(() => rows.evaluateAll(els => els.every(el => !el.getAnimations().length))).toBe(true);
  const tops = () => rows.evaluateAll(els => Object.fromEntries(els.map(el => {
    const row = el.querySelector<HTMLElement>('[data-sidebar-thread-id]')!;
    return [row.dataset.sidebarThreadId!, row.getBoundingClientRect().top];
  })));

  // Only count layers owned by these wrappers. Scrolling and the shell
  // can change the number of other layers from frame to frame.
  const cdp = browserName === 'chromium' ? await page.context().newCDPSession(page) : null;
  let samples = 0;
  let rowLayers = 0;
  if (cdp) {
    const { root } = await cdp.send('DOM.getDocument');
    const { nodeIds } = await cdp.send('DOM.querySelectorAll', { nodeId: root.nodeId, selector });
    expect(nodeIds).toHaveLength(4);
    const wrappers = new Set(await Promise.all(nodeIds.map(async nodeId =>
      (await cdp.send('DOM.describeNode', { nodeId })).node.backendNodeId)));
    cdp.on('LayerTree.layerTreeDidChange', ({ layers }) => {
      if (!layers) return;
      samples++;
      for (const layer of layers) {
        if (layer.drawsContent && layer.backendNodeId && wrappers.has(layer.backendNodeId)) rowLayers++;
      }
    });
    await cdp.send('LayerTree.enable');
  }

  const start = await tops();

  // Pause at creation so even a slow test worker sees the midpoint.
  await page.evaluate(selector => {
    const animate = Element.prototype.animate;
    Element.prototype.animate = function (frames, options) {
      const animation = animate.call(this, frames, options);
      if (this.matches(selector)) {
        animation.pause();
        animation.currentTime = Number(animation.effect!.getTiming().duration) / 2;
      }
      return animation;
    };
  }, selector);
  await rows.first().getByTestId('thread-row-pin').tap();
  await expect.poll(() => rows.evaluateAll(els => els.flatMap(el => el.getAnimations()).length)).toBe(4);
  const middle = await tops();
  await rows.evaluateAll(async els => {
    await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    for (const el of els) for (const animation of el.getAnimations()) animation.finish();
  });
  await expect.poll(() => rows.evaluateAll(els => els.every(el => getComputedStyle(el).transform === 'none'))).toBe(true);
  const end = await tops();
  for (const id of ids) {
    expect(middle[id]).toBeGreaterThan(Math.min(start[id], end[id]) + 1);
    expect(middle[id]).toBeLessThan(Math.max(start[id], end[id]) - 1);
  }
  if (cdp) {
    await cdp.detach();
    expect(samples).toBeGreaterThan(0);
    expect(rowLayers).toBe(0);
  }
});
