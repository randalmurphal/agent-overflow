// A late diagram shrinks while the reader is looking at the next
// paragraphs. Test the reading line itself, since the wrong scrollTop can
// be perfectly still while the text jumps by several lines.
import type { Locator } from '@playwright/test';
import { test, expect, type SeedResult } from './fixtures.js';
import { waitForBottomArrival, waitForScrollSettle, waitForWebFonts } from '../src/scroll.js';
import { holdDiagramRender } from './timeline-follow-helpers.js';
import {
  RESULT_LINE,
  advance,
  claudeScenario,
  emit,
  finishTextLines,
  openTextLines,
  startMock,
  waitForGate,
} from './agent-visibility-helpers.js';

// Exercise the desktop pane on both Chromium and the gate's WebKit project.
test.use({ viewport: { width: 1280, height: 800 }, deviceScaleFactor: 2, isMobile: false, hasTouch: false });

const READING_LINE = 'Reading here.';
const answer = [
  ['```mermaid', 'flowchart LR', ...Array.from({ length: 22 }, (_, i) => `  Job${i} --> Job${i + 1}`), '```'].join('\n'),
  'Build stages.',
  READING_LINE,
  ...Array.from({ length: 21 }, (_, i) => `Stage ${i} passed.`),
].join('\n\n');

async function parkReader(line: Locator, inDiagram: boolean) {
  await line.evaluate((p, diagram) => {
    const el = p.closest<HTMLElement>('[data-pane-scroller]')!;
    const box = el.querySelector('.mermaid-source-fallback')!.getBoundingClientRect();
    const gapStart = p.previousElementSibling!.getBoundingClientRect().bottom;
    const gapEnd = p.getBoundingClientRect().top;
    const target = diagram ? box.top + box.height / 2 : (gapStart + gapEnd) / 2;
    el.scrollTop += target - (el.getBoundingClientRect().top + 1);
  }, inDiagram);
}

for (const { edge, active } of [
  { edge: 'paragraph gap', active: false },
  { edge: 'paragraph gap', active: true },
  { edge: 'diagram source', active: false },
]) {
  test(`late diagram keeps the reading line at a ${edge} ${active ? 'during a reply' : 'while idle'}`, async ({ harness, page }) => {
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{
        name: 'Reading', repo: {},
        threads: [{
          title: 'Build', provider: 'claude',
          turns: [{ userText: 'Explain the build.', items: [{ kind: 'assistant_text', summary: answer }] }],
        }],
      }],
    });
    if (active) {
      await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('reading', [
        emit(openTextLines('status', 'Checking.')),
        { waitSignal: { name: 'finish' } },
        emit([...finishTextLines('status', ' Done.', 'Checking. Done.'), RESULT_LINE]),
      ]) });
    }
    const gate = await holdDiagramRender(page);
    try {
      await harness.open(page);
      await page.getByTestId('thread-row').click();
      const timeline = page.getByTestId('message-timeline-scroll');
      const line = timeline.getByText(READING_LINE, { exact: true });
      const chart = timeline.locator('.streamdown-mermaid-host');
      await expect.poll(gate.requested).toBe(true);
      await expect(line).toBeAttached();
      let mock = '';
      if (active) {
        const thread = seed.projects[0].threadIds[0];
        mock = await startMock(harness, thread);
        await harness.send(thread, 'Check again.');
        await waitForGate(harness, 'finish');
        await expect(timeline.getByText('Checking.', { exact: true })).toBeAttached();
      }
      await waitForWebFonts(page);
      await waitForBottomArrival(timeline);
      await waitForScrollSettle(timeline);

      // Leave follow with a wheel. Then place the reading edge precisely
      // because native wheel travel differs across engines.
      const bottom = await timeline.evaluate((el) => el.scrollTop);
      const pane = await page.getByTestId('message-timeline-viewport').boundingBox();
      await page.mouse.move(pane!.x + pane!.width / 2, pane!.y + pane!.height / 2);
      await page.mouse.wheel(0, -16);
      await waitForScrollSettle(timeline);
      expect(await timeline.evaluate((el) => el.scrollTop)).toBeLessThan(bottom);
      await parkReader(line, edge === 'diagram source');
      await waitForScrollSettle(timeline);

      const atEdge = await line.evaluate((p) => {
        const el = p.closest('[data-pane-scroller]')!;
        const y = el.getBoundingClientRect().top + 1;
        const source = el.querySelector('.mermaid-source-fallback')!.getBoundingClientRect();
        if (source.top < y && y < source.bottom) return 'diagram source';
        if (p.previousElementSibling!.getBoundingClientRect().bottom < y && y < p.getBoundingClientRect().top) {
          return 'paragraph gap';
        }
        return 'other';
      });
      expect(atEdge).toBe(edge);
      const lineTop = () => line.evaluate((el) => el.getBoundingClientRect().top);
      const chartHeight = () => chart.evaluate((el) => el.getBoundingClientRect().height);
      const before = await lineTop();
      const placeholder = await chartHeight();
      gate.release();
      await expect(chart.locator('.mermaid-source-fallback')).toHaveCount(0);
      await expect(chart.locator('svg[data-mermaid-svg]')).toBeAttached();
      await waitForScrollSettle(timeline);
      expect(placeholder - await chartHeight()).toBeGreaterThan(100);
      expect(Math.abs(await lineTop() - before)).toBeLessThanOrEqual(1);

      if (active) {
        const completed = harness.waitForEvent('provider:turn_completed');
        await advance(harness, mock, 'finish');
        await completed;
        await waitForScrollSettle(timeline);
        expect(Math.abs(await lineTop() - before)).toBeLessThanOrEqual(1);
      }
    } finally {
      gate.release();
    }
  });
}
