import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import '../../../app.css';
import ReviewPane from './ReviewPane.svelte';
import ReviewCompanion from './ReviewCompanion.svelte';
import { restoreCompanion, setReviewFile } from '../../stores/companionPanes.svelte';
import { companionSubjectKey } from '../../stores/companionSubject';
import { HOME_BACKEND } from '../../transport/backendKey';
import { virtualRowsPlaced, waitFor } from '../../../test/helpers/browserFrames';
import { makeStubPanelContext } from '../../../test/helpers/panelContext';
import { setBindingMock, setReviewDiffMock } from '../../../test/mocks/bindings-app';

let app: ReturnType<typeof mount> | undefined;
let target: HTMLDivElement;

function patch(path: string, text: string): string {
  return `diff --git a/${path} b/${path}\n--- a/${path}\n+++ b/${path}\n@@ -1 +1 @@\n-old\n+${text}\n`;
}

beforeEach(() => {
  target = document.createElement('div');
  target.style.cssText = 'height:700px;display:flex;position:relative';
  document.body.append(target);
  setBindingMock('GetThread', async () => ({ id: 'thread-1', workspacePath: '/repo' }));
  setBindingMock('GetGitStatus', async () => ({}));
  setReviewDiffMock('OpenWorkspaceDiff', async () => patch('workspace.ts', 'workspace content'));
  setBindingMock('GitListBranches', async () => [{ name: 'main', isCurrent: true, isDefault: true }]);
  setBindingMock('ListDiffReviewComments', async () => []);
  setBindingMock('ListThreadEditDiffs', async () => ({
    entries: [1, 2].map(i => ({ itemId: `tool:${i}`, payloadId: `pl-${i}`, turnIndex: 1,
      title: 'Edit', paths: ['repeated.ts'], insertions: 1, deletions: 1, createdAt: i })),
    turnLabels: [{ turnIndex: 1, label: 'Edit twice' }],
  }));
  setReviewDiffMock('OpenTurnEditsDiff', async () => patch('repeated.ts', 'first edit') + patch('repeated.ts', 'second edit'));
  setBindingMock('VerifyEditDiffs', async () => ({ expandablePaths: [] }));
  setBindingMock('HighlightSchemaVersion', async () => 'test-schema');
  setBindingMock('HighlightClassNames', async () => ['none']);
  setBindingMock('HighlightPatch', async () => ({ lines: [] }));
});

afterEach(async () => {
  if (app) await unmount(app);
  app = undefined;
  target.remove();
});

it('keeps the same line when a reload removes a file above a review covered by a source file', async () => {
  const ctx = makeStubPanelContext();
  const companion = restoreCompanion(ctx.paneId, 'review', 'review-companion');
  const body = 'diff --git a/main.ts b/main.ts\nnew file mode 100644\n--- /dev/null\n+++ b/main.ts\n@@ -0,0 +1,300 @@\n'
    + Array.from({ length: 300 }, (_, index) => `+line ${index + 1}\n`).join('');
  setReviewDiffMock('OpenWorkspaceDiff', async () => patch('above.ts', 'above') + body);
  setBindingMock('ReadWorkspaceText', async () => 'source');
  target.style.cssText += ';width:640px;flex-direction:column';
  app = mount(ReviewCompanion, { target, props: { ctx } });
  const stats = () => target.querySelector('[data-testid="review-diff-stats"]')?.textContent;
  await waitFor(() => !!stats()?.includes('2 files'), 'the first diff');
  const list = target.querySelector<HTMLElement>('[data-testid="review-scroll"]')!;
  const line = () => {
    const box = list.getBoundingClientRect();
    return document.elementFromPoint(box.left + 180, box.top + 80)?.closest<HTMLElement>('[data-testid="review-line-block"] > *');
  };
  await virtualRowsPlaced(list);
  list.scrollTop = 3_000;
  await waitFor(() => !!line(), 'a line in the second file');
  const before = line()!;
  const text = before.textContent;
  const top = before.getBoundingClientRect().top;

  setReviewDiffMock('OpenWorkspaceDiff', async () => body);
  target.querySelector<HTMLButtonElement>('[data-testid="review-reload"]')!.click();
  setReviewFile(companion, {
    backend: HOME_BACKEND, path: 'main.ts', workspacePath: '/repo', line: 1, col: 1,
    subject: companionSubjectKey(ctx), returnToReview: true,
  });
  flushSync();
  await waitFor(() => !!stats()?.includes('1 file'), 'the reload while reading the file');
  expect(getComputedStyle(list).visibility).toBe('hidden');
  target.querySelector<HTMLButtonElement>('[aria-label="Close file"]')!.click();
  flushSync();
  await virtualRowsPlaced(list);
  expect(line()?.textContent).toBe(text);
  expect(Math.abs(line()!.getBoundingClientRect().top - top)).toBeLessThanOrEqual(1);
});

for (const width of [400, 1100]) {
  it(`survives Edits → delayed Workspace without duplicate rows at ${width}px`, async () => {
    target.style.width = `${width}px`;
    app = mount(ReviewPane, { target, props: { ctx: makeStubPanelContext() } });
    await vi.waitFor(() => expect(target.textContent).toContain('workspace content'));
    // The scope selector is a menu: open it, pick the row.
    const select = async (value: string) => {
      target.querySelector<HTMLButtonElement>('[data-testid="review-scope-select"]')!.click();
      const row = await vi.waitFor(() => {
        const found = document.querySelector<HTMLElement>(`[data-testid="review-scope-option-${value}"]`);
        expect(found).not.toBeNull();
        return found!;
      });
      row.click();
    };
    for (let round = 0; round < 2; round++) {
      await select('edits');
      await vi.waitFor(() => expect(target.textContent).toContain('second edit'));
      let resolve!: (value: string) => void;
      const pending = new Promise<string>(done => { resolve = done; });
      const read = setReviewDiffMock('OpenWorkspaceDiff', () => pending);
      await select('workspace');
      try {
        await vi.waitFor(() => expect(read).toHaveBeenCalled());
        // Let Svelte and the real virtualizer render the pending-load state.
        await new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)));
        expect(target.textContent).not.toContain('failed to render');
        expect(target.textContent).not.toContain('requires a unique key');
      } finally {
        resolve(patch('workspace.ts', `workspace content ${round}`));
      }
      await vi.waitFor(() => expect(target.textContent).toContain(`workspace content ${round}`));
      expect(target.textContent).not.toContain('second edit');
    }
  });
}
