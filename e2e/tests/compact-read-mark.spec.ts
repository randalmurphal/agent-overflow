// The read mark under the compact layout (docs/decisions.md, "Sidebar,
// threads, drafts"): a turn that ends while the strip shows its thread is
// read, one that ends while the list shows stays unread, and it is read
// once the strip shows the thread again. Showing an open thread again
// reveals its pane without loading it, so that read is the page's own, made
// once the strip records the pane it shows.
import { test, expect, type SeedResult } from './fixtures.js';
import type { HarnessApp } from '../src/harness.js';
import { plainScenario, setScenario } from './thread-tools-helpers.js';

interface ReadState {
  latestTurnCompletedAt?: number | null;
  lastReadAt?: number | null;
}

async function readState(harness: HarnessApp, threadId: string): Promise<ReadState> {
  return harness.rpc<ReadState>('GetThread', threadId);
}

test('compact: a turn is read only while the strip shows its thread', async ({ harness, page }) => {
  test.setTimeout(120_000);
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'compact-read-mark', repo: {}, threads: [{
      title: 'Read mark',
      provider: 'claude',
      turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Hi.' }] }],
    }] }],
  });
  const project = seed.projects[0];
  const threadId = project.threadIds[0];
  await setScenario(harness, project.path, plainScenario({ name: 'compact-read-mark', provider: 'claude', texts: ['Done.'], afterTurns: 'repeatLast' }));

  await harness.open(page);
  const row = page.locator(`[data-sidebar-thread-id="${threadId}"]`);
  await row.tap();
  await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'thread');
  await expect(page.locator('[data-ui-surface="chat"]').filter({ visible: true })).toHaveAttribute('data-thread-id', threadId);

  // Shown: the turn's end is read.
  const before = (await readState(harness, threadId)).latestTurnCompletedAt ?? 0;
  await harness.send(threadId, 'First');
  await expect.poll(async () => {
    const state = await readState(harness, threadId);
    return (state.latestTurnCompletedAt ?? 0) > before && (state.lastReadAt ?? 0) >= (state.latestTurnCompletedAt ?? 0);
  }, { message: 'the turn that ends on the thread screen is read' }).toBe(true);

  // The list: the next turn's end stays unread.
  await page.getByTestId('compact-back').filter({ visible: true }).tap();
  await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'list');
  const shownEnd = (await readState(harness, threadId)).latestTurnCompletedAt ?? 0;
  await harness.send(threadId, 'Second');
  await expect.poll(async () => (await readState(harness, threadId)).latestTurnCompletedAt ?? 0).toBeGreaterThan(shownEnd);
  // Barrier: the page has applied every frame sent before this rename,
  // the turn's end among them, and has had its chance to read it.
  await harness.rpc('RenameThread', threadId, 'Read mark, ended');
  await expect(row).toContainText('Read mark, ended');
  const away = await readState(harness, threadId);
  expect(away.lastReadAt ?? 0).toBeLessThan(away.latestTurnCompletedAt ?? 0);

  // Shown again: read.
  await row.tap();
  await expect(page.locator('html')).toHaveAttribute('data-compact-screen', 'thread');
  await expect.poll(async () => {
    const state = await readState(harness, threadId);
    return (state.lastReadAt ?? 0) >= (state.latestTurnCompletedAt ?? 0);
  }, { message: 'the turn is read once the strip shows its thread again' }).toBe(true);
});
