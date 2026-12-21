// Compact tool headers keep the clock under the icon and label, including
// rows whose preview is a separate link. Tapping it toggles the command.
import { waitForWebFonts } from '../src/scroll.js';
import { test, expect } from './fixtures.js';
import {
  claudeScenario, emit, RESULT_LINE, seedAgentThread, startMock,
  textLines, thinkingLines, toolResultLine, toolUseLine,
} from './agent-visibility-helpers.js';

test.use({ viewport: { width: 320, height: 850 }, locale: 'es-MX' });

test('tool clocks fit beside narrow previews without increasing the command tap height', async ({ harness, page }) => {
  const id = await seedAgentThread(harness, 'tool-clocks', 'Tool row spacing');
  const tool = (key: string, name: string, input: Record<string, string>) => [
    toolUseLine(`msg-${key}`, key, name, input),
    toolResultLine(key, 'Done'),
  ];
  await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('tool-clocks', [emit([
    ...thinkingLines('plan', 'I will check the tool headers and the shared time formatter.'),
    ...tool('bash', 'Bash', { command: 'git diff --stat HEAD~1' }),
    ...tool('grep', 'Grep', { pattern: 'formatTimeOfDay' }),
    ...tool('read', 'Read', { file_path: 'src/components/ToolHeaderMeta.svelte' }),
    ...tool('edit', 'Edit', { file_path: 'src/utils/format.ts', old_string: 'hour', new_string: 'minute' }),
    ...textLines('answer', 'Checked.'), RESULT_LINE,
  ])]) });
  await harness.open(page);
  await page.getByTestId('thread-row').tap();
  await startMock(harness, id);
  await harness.send(id, 'Check the timestamp layout.');
  await harness.waitForEvent('provider:turn_completed');
  const run = page.getByTestId('activity-run');
  await expect(run).toHaveCount(1);
  if (await run.getAttribute('data-collapsed') === 'true') await run.getByTestId('activity-run-header').tap();

  const clocks = run.locator('.ao-tool-header time');
  await expect(clocks).toHaveCount(5);
  await waitForWebFonts(page);
  const positions = await clocks.evaluateAll((times) => times.map((el) => {
    const header = el.closest('.ao-tool-header')!;
    const label = header.querySelector('[data-testid$="-label-slot"]')!;
    const body = header.querySelector('[data-testid$="-body-slot"]')!;
    const time = el.getBoundingClientRect();
    return {
      label: label.textContent!,
      top: time.top, right: time.right,
      labelBottom: label.getBoundingClientRect().bottom,
      bodyLeft: body.getBoundingClientRect().left,
    };
  }));
  for (const row of positions) {
    expect(row.top, row.label).toBeGreaterThanOrEqual(row.labelBottom);
    expect(row.right, row.label).toBeLessThan(row.bodyLeft);
  }

  const command = run.getByTestId('command-output-toggle');
  expect((await run.getByTestId('command-output-row').boundingBox())!.height).toBe(44);
  await run.getByTestId('command-output-time').tap();
  await expect(command).toHaveAttribute('aria-expanded', 'true');
});
