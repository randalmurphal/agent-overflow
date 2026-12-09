// An expanded DiffFileBlock against the real span cache: it paints its rows
// with its own file's spans, reads its own file's entry once per block,
// wakes on eviction and on its own entry, and follows sibling landings only
// while its own entry is missing.
import { beforeEach, describe, expect, it } from 'vitest';
import { flushSync } from 'svelte';
import { render, waitFor } from '@testing-library/svelte';
import DiffFileBlock from './DiffFileBlock.svelte';
import {
  DIFF_SPAN_CACHE_MAX_BYTES,
  evictDiffSpansForThread,
  getSpansForFile,
  requestFileSpans,
} from '../../stores/diffSpanCache.svelte';
import type { PatchFile, PatchLine } from '../../utils/patchFiles';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { makeSettings } from '../../../test/helpers/settings';

function makeFile(path: string, body: string): PatchFile {
  const lines: PatchLine[] = [
    { type: 'meta', content: `diff --git a/${path} b/${path}` },
    { type: 'meta', content: '@@ -1,1 +1,1 @@' },
    { type: 'add', content: `+${body}` },
  ];
  return { path, kind: 'modified', additions: 1, deletions: 0, lines };
}

/** One keyword run per add line, `runPairs` long on the first line. */
function result(file: PatchFile, runPairs = 1) {
  return {
    lang: 'typescript',
    lines: file.lines.map((line, i) => (i === 0
      ? { r: Array.from({ length: runPairs * 2 }, () => 1) }
      : line.type === 'add' ? { r: [line.content.length - 1, 1] } : {})),
    truncated: false,
  };
}

/**
 * Renders `file` expanded and counts runs of its span request effect, the
 * one reader of `threadId` (EditorLink's `backend` prop memoizes its own).
 * A span lookup Svelte re-validates without a change wakes nothing, so it
 * does not count.
 */
function mountBlock(file: PatchFile) {
  const counter = { runs: 0 };
  const view = render(DiffFileBlock, {
    props: {
      file,
      get threadId() {
        counter.runs += 1;
        return 'thread-1';
      },
    },
  });
  return { view, counter };
}

const settle = async () => {
  for (let i = 0; i < 6; i += 1) await Promise.resolve();
  flushSync();
};

describe('DiffFileBlock span subscription', () => {
  beforeEach(async () => {
    setBindingMock('GetSettings', async () => makeSettings({ collapseDiffPreviews: false }));
    await loadSettings();
    setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
    setBindingMock('HighlightClassNames', async () => ['none', 'keyword']);
  });

  it('paints its rows with its own file\'s spans once they land', async () => {
    const mine = makeFile('src/painted.ts', 'const a = 1;');
    setBindingMock('HighlightPatch', async () => result(mine));
    const { view } = mountBlock(mine);
    await waitFor(() => expect(getSpansForFile(mine)).not.toBeNull());
    await waitFor(() => expect([...view.container.querySelectorAll('span.syntax-keyword')].map((span) => span.textContent)).toEqual(['const a = 1;']));
  });

  it('stays asleep while sibling files land once its own spans are in', async () => {
    const mine = makeFile('src/mine.ts', 'const a = 1;');
    const sibling = makeFile('src/sibling.ts', 'const b = 2;');
    const rpc = setBindingMock('HighlightPatch', async (req: { path: string }) =>
      result(req.path === mine.path ? mine : sibling));
    const { counter } = mountBlock(mine);
    await waitFor(() => expect(getSpansForFile(mine)).not.toBeNull());
    await settle();

    const runs = counter.runs;
    await requestFileSpans(sibling, 'thread-1');
    await settle();
    expect(getSpansForFile(sibling)).not.toBeNull();
    expect(counter.runs).toBe(runs);
    expect(rpc.mock.calls.filter(([req]) => (req as { path: string }).path === mine.path)).toHaveLength(1);
  });

  it('re-requests after an eviction', async () => {
    const mine = makeFile('src/evicted.ts', 'const a = 1;');
    const rpc = setBindingMock('HighlightPatch', async () => result(mine));
    mountBlock(mine);
    await waitFor(() => expect(getSpansForFile(mine)).not.toBeNull());
    evictDiffSpansForThread('thread-1');
    await settle();
    await waitFor(() => expect(getSpansForFile(mine)).not.toBeNull());
    expect(rpc).toHaveBeenCalledTimes(2);
  });

  it('retries a failed request when a sibling lands', async () => {
    const mine = makeFile('src/failing.ts', 'const a = 1;');
    const sibling = makeFile('src/ok.ts', 'const b = 2;');
    let failMine = true;
    const rpc = setBindingMock('HighlightPatch', async (req: { path: string }) => {
      if (req.path === mine.path && failMine) throw new Error('highlighter down');
      return result(req.path === mine.path ? mine : sibling);
    });
    mountBlock(mine);
    await waitFor(() => expect(rpc.mock.calls.filter(([req]) => (req as { path: string }).path === mine.path)).toHaveLength(1));
    await settle();
    expect(getSpansForFile(mine)).toBeNull();
    failMine = false;
    await requestFileSpans(sibling, 'thread-1');
    await waitFor(() => expect(getSpansForFile(mine)).not.toBeNull());
  });

  it('keeps expanded blocks resident when an unmounted file pushes the cache over budget', async () => {
    // Each entry is ~45% of the budget: the two expanded blocks fit, a third
    // file does not. Unpinned, the blocks would evict and refetch each other.
    const runPairs = Math.ceil((DIFF_SPAN_CACHE_MAX_BYTES * 0.45) / 8);
    const files = [
      makeFile('src/pinned-a.ts', 'const a = 1;'),
      makeFile('src/pinned-b.ts', 'const b = 2;'),
      makeFile('src/heavy.ts', 'const c = 3;'),
    ];
    const [a, b, heavy] = files;
    const rpc = setBindingMock('HighlightPatch', async (req: { path: string }) =>
      result(files.find((file) => file.path === req.path)!, runPairs));
    mountBlock(a);
    mountBlock(b);
    await waitFor(() => {
      expect(getSpansForFile(a)).not.toBeNull();
      expect(getSpansForFile(b)).not.toBeNull();
    });
    await settle();
    await requestFileSpans(heavy, 'thread-1');
    await settle();
    await settle();
    expect(getSpansForFile(a)).not.toBeNull();
    expect(getSpansForFile(b)).not.toBeNull();
    expect(rpc.mock.calls.filter(([req]) => (req as { path: string }).path !== heavy.path)).toHaveLength(2);
  });
});
