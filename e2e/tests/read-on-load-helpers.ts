// Shared by the specs that check loading a thread into a pane reads
// nothing (docs/decisions.md, "Sidebar, threads, drafts"):
// pane-layout-reload.spec.ts and compact-read-on-load.spec.ts.
import { expect, type SeedResult } from './fixtures.js';
import type { Page } from '@playwright/test';
import type { HarnessApp } from '../src/harness.js';
import { rowIn, shellIn } from './sidebar-sections-helpers.js';
import { awaitTurnCompleted, expectOutputTaken, setScenario, threadToolsScenario } from './thread-tools-helpers.js';

// Headless Chromium keeps every page visible; the page is told otherwise the
// way the browser would tell it.
export function setHidden(page: Page, hidden: boolean): Promise<void> {
  return page.evaluate((value) => {
    if (value) Object.defineProperty(document, 'hidden', { configurable: true, value: true });
    else Reflect.deleteProperty(document, 'hidden');
    document.dispatchEvent(new Event('visibilitychange'));
  }, hidden);
}

// A reload that comes back hidden, as a reload of a background tab does.
export async function reloadHidden(page: Page): Promise<void> {
  await page.addInitScript(() => Object.defineProperty(document, 'hidden', { configurable: true, value: true }));
  await page.reload();
}

export interface FlaggedThreads {
  /** The assistant's thread whose post raised a review flag. */
  flagged: string;
  /** A second thread with nothing to read. */
  other: string;
  /** Whether the flagged thread's flag is still pending on its computer. */
  pending(): Promise<boolean>;
  /**
   * Barrier: the page has applied every frame sent before a rename of the
   * flagged thread, a read stamp's among them.
   */
  caughtUp(page: Page): Promise<void>;
}

/**
 * Seed two threads, make the first an assistant's, and raise a review flag
 * on it with a post's needs. The post's second line, "Flagged it.", names
 * the thread's pane.
 */
export async function seedFlaggedThreads(harness: HarnessApp, name: string): Promise<FlaggedThreads> {
  const thread = (title: string, answer: string) => ({
    title,
    provider: 'claude',
    turns: [{ userText: `open ${title}`, items: [{ kind: 'assistant_text', summary: answer }] }],
  });
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name,
      repo: {},
      threads: [thread('Flagged', 'Flagged earlier.'), thread('Reading', 'The thread the user reads.')],
    }],
  });
  const project = seed.projects[0];
  const [flagged, other] = project.threadIds;
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });
  const { home } = await harness.rpc<{ home: string }>('HarnessMakeAssistant', flagged);
  await setScenario(harness, home, threadToolsScenario({
    name,
    provider: 'claude',
    turns: [{ steps: [{ call: { tool: 'thread_post', args: { text: 'Ready to merge\n\nFlagged it.', needs: 'review' } } }] }],
    afterTurns: 'silent',
  }));
  await harness.send(flagged, 'Flag it');
  await expectOutputTaken(harness, { cwd: home });
  await awaitTurnCompleted(harness, flagged);
  const flag = await harness.rpc<{ attention?: { kind: string } | null }>('GetThread', flagged);
  expect(flag.attention?.kind, 'the post raises a review flag').toBe('review');
  const pending = async () => {
    const row = await harness.rpc<{ attention?: { at: number } | null; lastReadAt?: number | null }>('GetThread', flagged);
    return row.attention != null && (row.lastReadAt ?? 0) < row.attention.at;
  };
  expect(await pending()).toBe(true);
  let renames = 0;
  return {
    flagged,
    other,
    pending,
    async caughtUp(page) {
      const title = `Flagged ${++renames}`;
      await harness.rpc('RenameThread', flagged, title);
      await expect(rowIn(page, flagged)).toContainText(title);
    },
  };
}

/** The flag line under the flagged thread's sidebar row. */
export function flagLineOf(page: Page, threadId: string) {
  return shellIn(page, threadId).getByTestId('thread-row-attention');
}
