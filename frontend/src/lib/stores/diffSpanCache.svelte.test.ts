import { beforeEach, describe, expect, it, vi } from 'vitest';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { getToasts } from './toast.svelte';
import {
  DIFF_SPAN_CACHE_MAX_BYTES,
  INCOMPLETE_RETRY_MS,
  diffSpanCacheGeneration,
  adoptDiffSpanOwner,
  evictDiffSpansForThread,
  getSpansForLine,
  getSpansForReviewFile,
  getSpansForReviewLine,
  HIGHLIGHT_MAX_PATCH_CHARS,
  needsReviewFileSpanRetry,
  requestFileSpans,
  requestReviewFileSpans,
  retainReviewFileSpanPin,
  seedPayloadPatchSpans,
  PaintedSpans,
  type PatchSpanSeedWire,
  __diffSpanCacheStatsForTest,
} from './diffSpanCache.svelte';
import { applyContextExpansion, nextExpansionVersion } from '../utils/diffContextExpansion';
import { contentKey } from '../utils/fnv1a';
import { parsePatchFiles, type PatchFile, type PatchLine } from '../utils/patchFiles';
import { parseReviewFiles } from '../utils/patchParser';
import { patchMemory, setPatchTextBudgetForTest } from '../utils/patchMemory.svelte';
import { streamPatch } from '../../test/helpers/streamedPatch';
import { resetSyntaxClassNamesForTest } from './syntaxSpans';

function makeFile(path: string, bodies: string[]): PatchFile {
  const lines: PatchLine[] = [
    { type: 'meta', content: `diff --git a/${path} b/${path}` },
    { type: 'meta', content: `@@ -1,1 +1,${bodies.length} @@` },
    ...bodies.map((body): PatchLine => ({ type: 'add', content: `+${body}` })),
  ];
  return { path, kind: 'modified', additions: bodies.length, deletions: 0, lines };
}

/** Plain-span result matching a file's line count. */
function plainResult(file: PatchFile) {
  return { lang: 'plaintext', lines: file.lines.map(() => ({})), truncated: false };
}

/** Result with one keyword run on every add line. */
function keywordResult(file: PatchFile) {
  return {
    lang: 'typescript',
    lines: file.lines.map((line) =>
      line.type === 'add' ? { r: [line.content.length - 1, 1] } : {},
    ),
    truncated: false,
  };
}

/** Spans derived from a row's text: one run per character, classed by
 * the character and the whole line, so another line's spans never equal
 * these. Meta rows carry none. */
function textSpans(content: string): { r: number[] } | Record<string, never> {
  if (content.startsWith('@@') || content.startsWith('diff ')) return {};
  let hash = 0;
  for (const char of content) hash = (hash * 31 + char.charCodeAt(0)) % 997;
  const r: number[] = [];
  for (const char of content) r.push(1, 1 + ((char.charCodeAt(0) * 31 + hash) % 997));
  return { r };
}

function textResult(file: PatchFile) {
  return { lang: 'typescript', lines: file.lines.map((line) => textSpans(line.content)), truncated: false };
}

// The checkout the primed workspace-scope request resolves content from —
// and therefore what its cache entry keys on.
const WS = { projectId: 'project-1', workspacePath: '/repo' };
const OTHER_WS = { projectId: 'project-1', workspacePath: '/wt/feature' };
const workspaceContext = { scope: 'workspace', commitSHA: '', headSHA: '', workspace: WS };

beforeEach(() => {
  setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
  setBindingMock('HighlightClassNames', async () => ['none', 'keyword']);
});

describe('requestFileSpans', () => {
  it('requests once per file content and aligns spans to line index', async () => {
    const file = makeFile('src/a.ts', ['const x = 1;', 'const y = 2;']);
    const rpc = setBindingMock('HighlightPatch', async () => keywordResult(file));

    await requestFileSpans(file, 'thread-1');

    expect(rpc).toHaveBeenCalledTimes(1);
    expect(rpc.mock.calls[0][0]).toEqual({
      path: 'src/a.ts',
      patch: file.lines.map((l) => l.content).join('\n'),
    });
    // Patch-aligned: meta lines plain, add lines carry their runs.
    expect(getSpansForLine(file, file.lines[0])?.r).toBeUndefined();
    expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const x = 1;'.length, 1]);
    expect(getSpansForLine(file, file.lines[3])?.r).toEqual(['const y = 2;'.length, 1]);

    // Second request (windowing remount) is a cache hit — no RPC.
    await requestFileSpans(file, 'thread-1');
    expect(rpc).toHaveBeenCalledTimes(1);
  });

  it('never sends a patch over the backend cap and records it as plain', async () => {
    const file = makeFile('src/huge.ts', ['x'.repeat(HIGHLIGHT_MAX_PATCH_CHARS)]);
    const rpc = setBindingMock('HighlightPatch', async () => keywordResult(file));

    await requestFileSpans(file, 'thread-1');
    await requestFileSpans(file, 'thread-1');

    expect(rpc).not.toHaveBeenCalled();
    expect(getSpansForLine(file, file.lines[2])).toBeNull();
  });

  it('serves review files by line index and shares entries across identical content', async () => {
    const patch = [
      'diff --git a/src/a.ts b/src/a.ts',
      '@@ -1,1 +1,2 @@',
      '+const x = 1;',
      '+const y = 2;',
    ].join('\n');
    const [file] = parseReviewFiles(patch);
    const rpc = setBindingMock('HighlightPatch', async () => keywordResult(makeFile('src/a.ts', ['const x = 1;', 'const y = 2;'])));

    await requestReviewFileSpans(file, 'thread-1');

    expect(rpc).toHaveBeenCalledTimes(1);
    expect(rpc.mock.calls[0][0]).toEqual({ path: 'src/a.ts', patch });
    const line = { content: '+const y = 2;', type: 'add' } as const;
    expect(getSpansForReviewLine(file, 3, line)?.r).toEqual(['const y = 2;'.length, 1]);

    // The same content parsed again (a reload) is the same entry.
    const [again] = parseReviewFiles(patch);
    await requestReviewFileSpans(again, 'thread-1');
    expect(rpc).toHaveBeenCalledTimes(1);
    expect(getSpansForReviewLine(again, 3, line)?.r).toEqual(['const y = 2;'.length, 1]);
  });

  it('reads a review file\'s evicted text again to key and send it', async () => {
    const pad = `diff --git a/pad.ts b/pad.ts\n@@ -1,0 +1,1 @@\n+${'p'.repeat(200)}\n`;
    const patch = [
      'diff --git a/src/a.ts b/src/a.ts',
      '@@ -1,1 +1,2 @@',
      '+const x = 1;',
      '+const y = 2;',
    ].join('\n');
    setPatchTextBudgetForTest(220);
    const { parser, files } = streamPatch(`${pad}${patch}\n`, 20);
    try {
      const file = files[1];
      expect(file.body.resident()).toBe(false);
      const line = { content: '+const y = 2;', type: 'add' } as const;
      expect(getSpansForReviewLine(file, 3, line)).toBeNull();
      const rpc = setBindingMock('HighlightPatch', async () => keywordResult(makeFile('src/a.ts', ['const x = 1;', 'const y = 2;'])));

      await requestReviewFileSpans(file, 'thread-1');

      expect(rpc).toHaveBeenCalledTimes(1);
      expect(rpc.mock.calls[0][0]).toEqual({ path: 'src/a.ts', patch });
      expect(getSpansForReviewLine(file, 3, line)?.r).toEqual(['const y = 2;'.length, 1]);
    } finally {
      parser.store.dispose();
      setPatchTextBudgetForTest(null);
    }
  });

  it('requests nothing for text that can no longer be read, and reports nothing', async () => {
    const pad = `diff --git a/pad.ts b/pad.ts\n@@ -1,0 +1,1 @@\n+${'p'.repeat(200)}\n`;
    setPatchTextBudgetForTest(220);
    const { parser, files, source } = streamPatch(`${pad}diff --git a/src/a.ts b/src/a.ts\n@@ -1,1 +1,1 @@\n+const x = 1;\n`, 20);
    try {
      source.read.mockRejectedValue(new Error('review diff: not open'));
      const rpc = setBindingMock('HighlightPatch', async () => ({ lang: 'plaintext', lines: [], truncated: false }));

      await requestReviewFileSpans(files[1], 'thread-1');

      expect(rpc).not.toHaveBeenCalled();
      expect(getToasts()).toEqual([]);
    } finally {
      parser.store.dispose();
      setPatchTextBudgetForTest(null);
    }
  });

  it('sends nothing when a keyed file\'s text can no longer be read, and reports nothing', async () => {
    const pad = `diff --git a/pad.ts b/pad.ts\n@@ -1,0 +1,1 @@\n+${'p'.repeat(200)}\n`;
    // A store that ends with all of its text keeps it, so this one
    // evicts as it arrives; the file is keyed once read back.
    setPatchTextBudgetForTest(1);
    const { parser, files, source } = streamPatch(`${pad}diff --git a/src/a.ts b/src/a.ts\n@@ -1,1 +1,1 @@\n+const x = 1;\n`, 20);
    try {
      const file = files[1];
      setPatchTextBudgetForTest(null);
      expect(await file.body.whenResident(() => file.body.contentKey())).not.toBeNull();
      setPatchTextBudgetForTest(1);
      patchMemory.enforce();
      expect(file.body.resident()).toBe(false);
      source.read.mockRejectedValue(new Error('review diff: not open'));
      const rpc = setBindingMock('HighlightPatch', async () => ({ lang: 'plaintext', lines: [], truncated: false }));
      const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});

      await requestReviewFileSpans(file, 'thread-1');

      expect(rpc).not.toHaveBeenCalled();
      expect(warn).not.toHaveBeenCalled();
      expect(getToasts()).toEqual([]);
      warn.mockRestore();
    } finally {
      parser.store.dispose();
      setPatchTextBudgetForTest(null);
    }
  });

  it('never sends a review file over the backend cap', async () => {
    const [file] = parseReviewFiles([
      'diff --git a/src/huge.ts b/src/huge.ts',
      '@@ -1,1 +1,1 @@',
      `+${'x'.repeat(HIGHLIGHT_MAX_PATCH_CHARS)}`,
    ].join('\n'));
    const rpc = setBindingMock('HighlightPatch', async () => ({ lang: 'plaintext', lines: [], truncated: false }));

    await requestReviewFileSpans(file, 'thread-1');

    expect(rpc).not.toHaveBeenCalled();
    expect(getSpansForReviewLine(file, 2, { content: '+x', type: 'add' })).toBeNull();
  });

  it('dedupes concurrent requests for the same content', async () => {
    const file = makeFile('src/b.ts', ['let a;']);
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    const rpc = setBindingMock('HighlightPatch', async () => {
      await gate;
      return keywordResult(file);
    });

    const first = requestFileSpans(file, 'thread-1');
    const second = requestFileSpans(file, 'thread-1');
    release();
    await Promise.all([first, second]);

    expect(rpc).toHaveBeenCalledTimes(1);
    expect(getSpansForLine(file, file.lines[2])).not.toBeNull();
  });

  it('caches empty-success (all-plain) results', async () => {
    const file = makeFile('src/plain.xyz', ['whatever']);
    const rpc = setBindingMock('HighlightPatch', async () => plainResult(file));

    await requestFileSpans(file, 'thread-1');
    await requestFileSpans(file, 'thread-1');

    // Unknown language → plain spans is the backend's authoritative
    // answer; it must not be re-requested on every effect run.
    expect(rpc).toHaveBeenCalledTimes(1);
    expect(getSpansForLine(file, file.lines[2])?.r).toBeUndefined();
  });

  it('never caches a rejection and retries on the next request', async () => {
    const file = makeFile('src/flaky.ts', ['const x = 1;']);
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const toastsBefore = getToasts().length;
    let calls = 0;
    const rpc = setBindingMock('HighlightPatch', async () => {
      calls += 1;
      if (calls === 1) throw new Error('transient');
      return keywordResult(file);
    });

    await requestFileSpans(file, 'thread-1');
    expect(getSpansForLine(file, file.lines[2])).toBeNull();
    // Degraded signal: one toast per extension, plus a console warning.
    expect(getToasts().length).toBe(toastsBefore + 1);
    expect(warnSpy).toHaveBeenCalled();

    await requestFileSpans(file, 'thread-1');
    expect(rpc).toHaveBeenCalledTimes(2);
    expect(getSpansForLine(file, file.lines[2])).not.toBeNull();

    // A second failure on the same extension does not toast again.
    const other = makeFile('src/other.ts', ['let z;']);
    setBindingMock('HighlightPatch', async () => { throw new Error('again'); });
    await requestFileSpans(other, 'thread-1');
    expect(getToasts().length).toBe(toastsBefore + 1);
    warnSpy.mockRestore();
  });

  it('uses HighlightPatchWithContext when scope context is passed', async () => {
    const file = makeFile('src/scoped.ts', ['const x = 1;']);
    const primed = setBindingMock('HighlightPatchWithContext', async () => keywordResult(file));
    const unprimed = setBindingMock('HighlightPatch', async () => plainResult(file));

    await requestFileSpans(file, 'thread-1', workspaceContext);

    expect(primed).toHaveBeenCalledTimes(1);
    expect(primed.mock.calls[0]).toEqual([
      // The CHECKOUT, not the thread: workspace scope primes out of the
      // directory, so a placeholder review primes exactly like a real one.
      WS,
      {
        scope: 'workspace',
        commitSHA: '',
        headSHA: '',
        path: 'src/scoped.ts',
        patch: file.lines.map((l) => l.content).join('\n'),
        // Non-edits scopes carry the neutral edit selection.
        editPayloadId: '',
        editTurnIndex: -1,
      },
    ]);
    expect(unprimed).not.toHaveBeenCalled();
  });

  // The subject split: the edits scope's priming content comes out of the
  // THREAD's persisted snapshots, every other scope's out of the checkout.
  // Sending an edits request to the workspace RPC would resolve the wrong
  // content (the file as it is NOW, not as the edit left it).
  it('routes the edits scope to HighlightEditPatchWithContext with the thread id', async () => {
    const file = makeFile('src/edited.ts', ['const e = 1;']);
    const edits = setBindingMock('HighlightEditPatchWithContext', async () => keywordResult(file));
    const checkout = setBindingMock('HighlightPatchWithContext', async () => plainResult(file));
    const editsContext = {
      scope: 'edits',
      commitSHA: '',
      headSHA: '',
      workspace: WS,
      threadId: 'thread-1',
      editPayloadId: 'payload-7',
      editTurnIndex: -1,
    };

    await requestFileSpans(file, 'thread-1', editsContext);

    expect(checkout).not.toHaveBeenCalled();
    expect(edits.mock.calls[0]?.[0]).toBe('thread-1');
    expect(getSpansForLine(file, file.lines[2], editsContext)?.r).toEqual([
      'const e = 1;'.length,
      1,
    ]);

    // Keyed on the THREAD: the same checkout under another thread's edit
    // history is a different priming input and must re-request.
    await requestFileSpans(file, 'thread-2', { ...editsContext, threadId: 'thread-2' });
    expect(edits).toHaveBeenCalledTimes(2);
  });

  // The placeholder case this whole workspace-ref rework exists for: a
  // review pane on a draft placeholder has no thread row, and it must still
  // get PRIMED spans — the checkout it names is all the RPC ever needed.
  it('primes a draft placeholder review through the workspace RPC', async () => {
    const file = makeFile('src/placeholder.ts', ['const p = 1;']);
    const primed = setBindingMock('HighlightPatchWithContext', async () => keywordResult(file));
    const unprimed = setBindingMock('HighlightPatch', async () => plainResult(file));
    // The synthetic row id a placeholder carries — a real owner for
    // eviction, never ''.
    const placeholderId = 'draft:pane-1:project-1:chat:1700000000000';

    await requestFileSpans(file, placeholderId, workspaceContext);

    expect(primed).toHaveBeenCalledTimes(1);
    expect(primed.mock.calls[0]?.[0]).toEqual(WS);
    expect(unprimed).not.toHaveBeenCalled();
    expect(getSpansForLine(file, file.lines[2], workspaceContext)?.r).toEqual([
      'const p = 1;'.length,
      1,
    ]);
  });

  // A pr-anchor review names no clone, so there is nothing to prime FROM.
  // Taking the unprimed path directly is the point: the alternative is one
  // refused priming round trip per file to learn the same thing.
  it('takes the unprimed path when the context names no subject', async () => {
    const file = makeFile('src/anchor.ts', ['const a = 1;']);
    const primed = setBindingMock('HighlightPatchWithContext', async () => keywordResult(file));
    const unprimed = setBindingMock('HighlightPatch', async () => keywordResult(file));

    await requestFileSpans(file, 'thread-1', {
      scope: 'pr',
      commitSHA: '',
      headSHA: 'head-sha',
      workspace: { projectId: '', workspacePath: '' },
    });

    expect(primed).not.toHaveBeenCalled();
    expect(unprimed).toHaveBeenCalledTimes(1);
  });

  // '' would be a shared "nobody" owner that evictDiffSpansForThread
  // refuses to look at, so every entry filed under it would outlive its
  // consumer. Callers always hold a real id; passing '' is a call-site bug.
  it('refuses an empty owner id', async () => {
    const file = makeFile('src/owner.ts', ['const o = 1;']);
    setBindingMock('HighlightPatch', async () => keywordResult(file));
    await expect(requestFileSpans(file, '')).rejects.toThrow(/real owner id/);
  });

  it('falls back to HighlightPatch when the primed RPC rejects and does not retry the primed path', async () => {
    const file = makeFile('src/remote.ts', ['const x = 1;']);
    const primed = setBindingMock('HighlightPatchWithContext', async () => {
      throw new Error('method HighlightPatchWithContext not available remotely');
    });
    const unprimed = setBindingMock('HighlightPatch', async () => keywordResult(file));

    await requestFileSpans(file, 'thread-1', workspaceContext);
    expect(unprimed).toHaveBeenCalledTimes(1);
    expect(getSpansForLine(file, file.lines[2], workspaceContext)).not.toBeNull();

    // The primed attempt is recorded under the scoped key:
    // re-requesting with context is a cache hit, not another doomed
    // priming round trip.
    await requestFileSpans(file, 'thread-1', workspaceContext);
    expect(primed).toHaveBeenCalledTimes(1);
    expect(unprimed).toHaveBeenCalledTimes(1);
  });

  it('keys primed results per (subject, scope) — identical patch bytes do not alias across contexts', async () => {
    // Two CHECKOUTS can hold the same path + patch text over DIFFERENT
    // underlying file content (the priming input), so a primed result must
    // never be served across contexts. The key is the subject the RPC
    // resolved through, which for every scope but edits is the workspace —
    // two threads sharing one worktree legitimately share the entry.
    const file = makeFile('src/ctx.ts', ['const x = 1;']);
    const otherContext = { ...workspaceContext, workspace: OTHER_WS };
    const primed = setBindingMock('HighlightPatchWithContext', async (ws: { workspacePath: string }) =>
      ws.workspacePath === '/repo' ? keywordResult(file) : plainResult(file),
    );

    await requestFileSpans(file, 'thread-a', workspaceContext);
    await requestFileSpans(file, 'thread-b', otherContext);
    expect(primed).toHaveBeenCalledTimes(2);

    expect(getSpansForLine(file, file.lines[2], workspaceContext)?.r).toEqual([
      'const x = 1;'.length,
      1,
    ]);
    expect(getSpansForLine(file, file.lines[2], otherContext)?.r).toBeUndefined();

    // A second thread on the SAME checkout shares the entry: same subject,
    // same priming input, so a second round trip would buy nothing.
    await requestFileSpans(file, 'thread-c', workspaceContext);
    expect(primed).toHaveBeenCalledTimes(2);

    // Distinct scopes within one checkout key apart.
    await requestFileSpans(file, 'thread-a', {
      scope: 'commit',
      commitSHA: 'a1b2c3d',
      headSHA: '',
      workspace: WS,
    });
    expect(primed).toHaveBeenCalledTimes(3);
  });

  it('scoped reads fall back to the unprimed entry until the primed result lands', async () => {
    const file = makeFile('src/fallback.ts', ['const x = 1;']);
    setBindingMock('HighlightPatch', async () => keywordResult(file));
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    setBindingMock('HighlightPatchWithContext', async () => {
      await gate;
      return plainResult(file);
    });

    await requestFileSpans(file, 'thread-1');
    const pending = requestFileSpans(file, 'thread-1', workspaceContext);

    // Primed in flight: the scoped read serves the shared unprimed
    // entry rather than nothing.
    expect(getSpansForLine(file, file.lines[2], workspaceContext)?.r).toEqual([
      'const x = 1;'.length,
      1,
    ]);

    release();
    await pending;
    // Primed result landed: the scoped read now prefers it.
    expect(
      getSpansForLine(file, file.lines[2], workspaceContext)?.r,
    ).toBeUndefined();
    // The unprimed entry is untouched for unscoped consumers.
    expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const x = 1;'.length, 1]);
  });

  it('serves a surface\'s painted colors by line text until the exact result lands', async () => {
    // A rebuilt file (expansion, reload, refresh) is a new content key,
    // so its own spans need a round trip. Lines whose text the surface
    // painted before keep exactly those colors meanwhile; lines it never
    // painted render plain; the exact result replaces both.
    const painted = new PaintedSpans();
    const before = parsePatchFiles([
      'diff --git a/exp.ts b/exp.ts',
      '@@ -5,2 +5,2 @@',
      ' const kept = 1;',
      '-const removed = 2;',
      '+const added = 2;',
    ].join('\n'))[0];
    setBindingMock('HighlightPatch', async () => textResult(before));
    await requestFileSpans(before, 'thread-1');
    for (const line of before.lines) getSpansForLine(before, line, null, painted);

    // Fresh parse, as after a refresh: no PatchLine is shared.
    const after = parsePatchFiles([
      'diff --git a/exp.ts b/exp.ts',
      '@@ -4,3 +4,3 @@',
      ' above();',
      ' const kept = 1;',
      '-const removed = 2;',
      '+const added = 3;',
    ].join('\n'))[0];
    const byContent = (file: PatchFile, content: string) => file.lines.find((line) => line.content === content)!;
    for (const content of [' const kept = 1;', '-const removed = 2;']) {
      expect(getSpansForLine(after, byContent(after, content), null, painted)).toEqual(textSpans(content));
    }
    expect(getSpansForLine(after, byContent(after, ' above();'), null, painted)).toBeNull();
    expect(getSpansForLine(after, byContent(after, '+const added = 3;'), null, painted)).toBeNull();
    // Without the surface's colors (chat cards) nothing carries over.
    expect(getSpansForLine(after, byContent(after, ' const kept = 1;'))).toBeNull();

    setBindingMock('HighlightPatch', async () => textResult(after));
    await requestFileSpans(after, 'thread-1');
    for (const line of after.lines.filter((candidate) => candidate.type !== 'meta')) {
      expect(getSpansForLine(after, line, null, painted)).toEqual(textSpans(line.content));
    }
  });

  it('keeps painted colors per path and replaces them with each new paint', async () => {
    const painted = new PaintedSpans();
    const first = makeFile('src/a.ts', ['const x = 1;', 'const y = 2;']);
    setBindingMock('HighlightPatch', async () => textResult(first));
    await requestFileSpans(first, 'thread-1');
    getSpansForLine(first, first.lines[2], null, painted);

    // Same text in another file: never that file's colors.
    const other = makeFile('src/b.ts', ['const x = 1;']);
    expect(getSpansForLine(other, other.lines[2], null, painted)).toBeNull();

    // A newer paint of the path replaces the older one wholesale.
    const second = makeFile('src/a.ts', ['const x = 1;', 'let z = 3;']);
    setBindingMock('HighlightPatch', async () => ({
      lang: 'typescript',
      lines: second.lines.map((line) => (line.type === 'add' ? { r: [line.content.length - 1, 1] } : {})),
      truncated: false,
    }));
    await requestFileSpans(second, 'thread-1');
    getSpansForLine(second, second.lines[2], null, painted);
    const third = makeFile('src/a.ts', ['const x = 1;', 'const y = 2;', 'let w = 4;']);
    expect(getSpansForLine(third, third.lines[2], null, painted)?.r).toEqual(['const x = 1;'.length, 1]);
    expect(getSpansForLine(third, third.lines[3], null, painted)).toBeNull();

    // Marker rows never carry spans, even when their text matches.
    expect(painted.lookup('src/a.ts', { type: 'marker', content: '+const x = 1;' })).toBeNull();

    painted.retain(['src/b.ts']);
    expect(getSpansForLine(third, third.lines[2], null, painted)).toBeNull();
    getSpansForLine(second, second.lines[2], null, painted);
    painted.clear();
    expect(getSpansForLine(third, third.lines[2], null, painted)).toBeNull();
  });

  it('paints a new array identity with an existing content-key entry on its first read', async () => {
    // Reload + repeating the same expansion rebuilds the array (new
    // identity, fresh context-line objects) with patch text whose
    // content key already has a landed entry. The FIRST render read
    // must resolve it — the request effect runs after render and its
    // cache hit bumps nothing, so a miss here would stay plain forever.
    const patchText = [
      'diff --git a/rekey.ts b/rekey.ts',
      '@@ -5,2 +5,2 @@',
      ' const kept = 1;',
      '-const removed = 2;',
      '+const added = 2;',
    ].join('\n');
    const file = parseReviewFiles(patchText)[0];
    const stateA = { lines: new Map([[4, 'above()']]), eofLine: null, version: nextExpansionVersion() };
    const expandedA = applyContextExpansion(file, stateA);
    setBindingMock('HighlightPatch', async () => ({
      lang: 'typescript',
      lines: Array.from({ length: expandedA.body.lineCount }, () => ({ r: [1, 1] })),
      truncated: false,
    }));
    await requestReviewFileSpans(expandedA, 'thread-1');

    // Same expansion content under a NEW state (post-reload): a new
    // body, identical patch text.
    const stateB = { lines: new Map([[4, 'above()']]), eofLine: null, version: nextExpansionVersion() };
    const expandedB = applyContextExpansion(file, stateB);
    expect(expandedB).not.toBe(expandedA);
    expect(expandedB.body).not.toBe(expandedA.body);

    const lineIndex = expandedB.body.toPatchLines().findIndex((line) => line.content === ' above()');
    expect(getSpansForReviewLine(expandedB, lineIndex, { content: ' above()', type: 'context' })?.r).toEqual([1, 1]);
  });

  it('a new lines-array identity (gap expansion) is a new content key', async () => {
    const file = makeFile('src/expand.ts', ['const x = 1;']);
    const rpc = setBindingMock('HighlightPatch', async () => keywordResult(file));
    await requestFileSpans(file, 'thread-1');

    const expanded = makeFile('src/expand.ts', ['const x = 1;', 'const y = 2;']);
    setBindingMock('HighlightPatch', async () => keywordResult(expanded));
    await requestFileSpans(expanded, 'thread-1');

    expect(rpc).toHaveBeenCalledTimes(1); // first fixture's RPC
    expect(getSpansForLine(expanded, expanded.lines[3])).not.toBeNull();
    // The old identity still resolves until evicted.
    expect(getSpansForLine(file, file.lines[2])).not.toBeNull();
  });

  it('resolves shared PatchLine objects through each array identity independently', async () => {
    // Gap expansion reuses the base array's PatchLine objects in a new
    // array where they sit at different indices. Each view must
    // resolve through its OWN array's entry — the expanded
    // registration must not hijack the base view's lookups.
    const base = makeFile('src/shared-lines.ts', ['const x = 1;']);
    setBindingMock('HighlightPatch', async () => keywordResult(base));
    await requestFileSpans(base, 'thread-1');

    const sharedLine = base.lines[2];
    const expandedLines: PatchLine[] = [
      base.lines[0],
      base.lines[1],
      { type: 'context', content: ' // context above' },
      sharedLine,
    ];
    const expanded: PatchFile = { ...base, lines: expandedLines };

    // Expanded file registered but its spans NOT yet landed.
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    setBindingMock('HighlightPatch', async () => {
      await gate;
      return keywordResult(expanded);
    });
    const pending = requestFileSpans(expanded, 'thread-1');

    // Base view still resolves its own entry; expanded view is plain
    // until its result lands.
    expect(getSpansForLine(base, sharedLine)?.r).toEqual(['const x = 1;'.length, 1]);
    expect(getSpansForLine(expanded, sharedLine)).toBeNull();

    release();
    await pending;
    // Both resolve now, each at its own index.
    expect(getSpansForLine(base, sharedLine)).not.toBeNull();
    expect(getSpansForLine(expanded, sharedLine)?.r).toEqual(['const x = 1;'.length, 1]);
  });

  it('sends conflict marker and fold rows as non-content marker lines', async () => {
    const rpc = setBindingMock('HighlightPatch', async () => ({
      lang: 'typescript',
      lines: [],
      truncated: false,
    }));
    const lines: PatchLine[] = [
      { type: 'meta', content: '@@ -1,2 +1,2 @@' },
      { type: 'marker', content: '<<<<<<< base `unterminated' },
      { type: 'add', content: '+const x = 1;' },
      { type: 'context', content: ' tail', fold: { id: 1, lines: 4 } },
    ];
    const file: PatchFile = { path: 'src/conflict.ts', kind: 'modified', additions: 1, deletions: 0, lines };

    await requestFileSpans(file, 'thread-1');

    // Marker/fold content never reaches the parser as context lines —
    // an unlucky marker label (backtick, quote) would poison the
    // reconstructed documents.
    expect((rpc.mock.calls[0][0] as { patch: string }).patch).toBe(
      '@@ -1,2 +1,2 @@\n\\ marker\n+const x = 1;\n\\ marker',
    );
  });

  it('discards a result whose last owner was evicted mid-flight', async () => {
    const file = makeFile('src/departed.ts', ['const x = 1;']);
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    setBindingMock('HighlightPatch', async () => {
      await gate;
      return keywordResult(file);
    });

    const pending = requestFileSpans(file, 'thread-1');
    const before = diffSpanCacheGeneration();
    evictDiffSpansForThread('thread-1');
    // The discarded result is invisible; the bump is what tells a
    // mounted consumer (same-thread reload) to re-request.
    expect(diffSpanCacheGeneration()).toBeGreaterThan(before);
    release();
    await pending;

    // Inserting would resurrect an entry no thread can evict.
    expect(__diffSpanCacheStatsForTest().entries).toBe(0);
    expect(getSpansForLine(file, file.lines[2])).toBeNull();
  });

  it('a same-thread reload mid-flight starts a fresh request and discards the stale result', async () => {
    // Reload (same-thread re-switch) while a request is pending: the
    // mounted consumer re-registers on the generation bump BEFORE the
    // old RPC settles. The old flight was computed against pre-reload
    // state (scoped requests prime from the workspace), so it must be
    // invalidated — not deduped into — and its late result discarded.
    const file = makeFile('src/reloaded.ts', ['const x = 1;']);
    let releaseStale!: () => void;
    const staleGate = new Promise<void>((resolve) => { releaseStale = resolve; });
    const staleRPC = setBindingMock('HighlightPatch', async () => {
      await staleGate;
      return plainResult(file);
    });
    const stale = requestFileSpans(file, 'thread-1');
    await vi.waitFor(() => expect(staleRPC).toHaveBeenCalledOnce());

    evictDiffSpansForThread('thread-1');

    const rpc = setBindingMock('HighlightPatch', async () => keywordResult(file));
    await requestFileSpans(file, 'thread-1');
    expect(rpc).toHaveBeenCalledTimes(1);
    expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const x = 1;'.length, 1]);

    releaseStale();
    await stale;
    // The pre-reload result arrived late: still the fresh spans.
    expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const x = 1;'.length, 1]);
    expect(__diffSpanCacheStatsForTest().entries).toBe(1);
  });

  it('retries an incomplete result after the damping window instead of memoizing it for the session', async () => {
    vi.useFakeTimers();
    try {
      const file = makeFile('src/slow.ts', ['const x = 1;']);
      let calls = 0;
      const rpc = setBindingMock('HighlightPatch', async () => {
        calls += 1;
        return calls === 1 ? { ...plainResult(file), incomplete: true } : keywordResult(file);
      });

      await requestFileSpans(file, 'thread-1');
      // The partial result displays, and within the damping window a
      // re-run (generation bump) just touches — no re-parse storm.
      await requestFileSpans(file, 'thread-1');
      expect(rpc).toHaveBeenCalledTimes(1);

      vi.advanceTimersByTime(INCOMPLETE_RETRY_MS);
      await requestFileSpans(file, 'thread-1');
      expect(rpc).toHaveBeenCalledTimes(2);
      // The complete retry replaces the partial entry permanently.
      expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const x = 1;'.length, 1]);
      vi.advanceTimersByTime(INCOMPLETE_RETRY_MS);
      await requestFileSpans(file, 'thread-1');
      expect(rpc).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it('a failed incomplete refresh consumes the damping window', async () => {
    vi.useFakeTimers();
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
    try {
      const file = makeFile('src/slow-flaky.ts', ['const x = 1;']);
      let calls = 0;
      const rpc = setBindingMock('HighlightPatch', async () => {
        calls += 1;
        if (calls === 1) return { ...plainResult(file), incomplete: true };
        if (calls === 2) throw new Error('transient');
        return keywordResult(file);
      });

      await requestFileSpans(file, 'thread-1');
      vi.advanceTimersByTime(INCOMPLETE_RETRY_MS);
      await requestFileSpans(file, 'thread-1'); // aged retry → rejects
      expect(rpc).toHaveBeenCalledTimes(2);

      // The failure stamped a fresh window: the next bump must NOT
      // retry immediately, and the partial entry keeps displaying.
      await requestFileSpans(file, 'thread-1');
      expect(rpc).toHaveBeenCalledTimes(2);
      expect(getSpansForLine(file, file.lines[2])).not.toBeNull();

      vi.advanceTimersByTime(INCOMPLETE_RETRY_MS);
      await requestFileSpans(file, 'thread-1');
      expect(rpc).toHaveBeenCalledTimes(3);
      expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const x = 1;'.length, 1]);
    } finally {
      warnSpy.mockRestore();
      vi.useRealTimers();
    }
  });

  it('drops the ownership record when a request fails', async () => {
    const file = makeFile('src/failing.ts', ['const f = 1;']);
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
    setBindingMock('HighlightPatch', async () => { throw new Error('down'); });

    await requestFileSpans(file, 'thread-1');
    // No entry landed: keeping the record would accumulate one orphan
    // owner set per failed content key for the thread's lifetime.
    expect(__diffSpanCacheStatsForTest().ownerKeys).toBe(0);

    // A retry re-registers and succeeds normally.
    setBindingMock('HighlightPatch', async () => keywordResult(file));
    await requestFileSpans(file, 'thread-1');
    expect(__diffSpanCacheStatsForTest().ownerKeys).toBe(1);
    expect(getSpansForLine(file, file.lines[2])).not.toBeNull();
    warnSpy.mockRestore();
  });
});

describe('byte-budget eviction', () => {
  function hugeResult(file: PatchFile, runPairs: number) {
    return {
      lang: 'typescript',
      lines: [{ r: Array.from({ length: runPairs }, () => 1) }, ...file.lines.slice(1).map(() => ({}))],
      truncated: false,
    };
  }

  it('evicts the oldest entry and its ownership record under byte pressure', async () => {
    // Two entries at ~5/8 of the budget each: inserting the second
    // evicts the first, including its keyThreads record — otherwise a
    // long-lived thread accumulates one orphaned owner set per evicted
    // patch version.
    const runPairs = Math.ceil((DIFF_SPAN_CACHE_MAX_BYTES * 0.625) / 8);
    const first = makeFile('src/big-a.ts', ['const a = 1;']);
    const second = makeFile('src/big-b.ts', ['const b = 2;']);
    setBindingMock('HighlightPatch', async (req: { path: string }) =>
      hugeResult(req.path === 'src/big-a.ts' ? first : second, runPairs),
    );

    await requestFileSpans(first, 'thread-1');
    const generationBefore = diffSpanCacheGeneration();
    await requestFileSpans(second, 'thread-1');

    const stats = __diffSpanCacheStatsForTest();
    expect(stats.entries).toBe(1);
    expect(stats.ownerKeys).toBe(1);
    expect(getSpansForLine(first, first.lines[0])).toBeNull();
    expect(getSpansForLine(second, second.lines[0])).not.toBeNull();
    // The eviction is visible to request effects: generation moved.
    expect(diffSpanCacheGeneration()).toBeGreaterThan(generationBefore);

    // A re-request after eviction works (ownership re-registers).
    await requestFileSpans(first, 'thread-1');
    expect(getSpansForLine(first, first.lines[0])).not.toBeNull();
  });

  it('never evicts hot entries — a mounted working set over budget stays resident instead of looping', async () => {
    // The request effects re-run on every generation bump and touch
    // their entries. If eviction could remove a touched (hot) entry,
    // two mounted files over the combined budget would evict each
    // other forever, one RPC per cycle.
    const runPairs = Math.ceil((DIFF_SPAN_CACHE_MAX_BYTES * 0.625) / 8);
    const first = makeFile('src/hot-a.ts', ['const a = 1;']);
    const second = makeFile('src/hot-b.ts', ['const b = 2;']);
    const rpc = setBindingMock('HighlightPatch', async (req: { path: string }) =>
      hugeResult(req.path === 'src/hot-a.ts' ? first : second, runPairs),
    );

    await requestFileSpans(first, 'thread-1');
    await requestFileSpans(second, 'thread-1'); // evicts first (cold)
    // Both consumers re-request on the bump: second is a hit (touch →
    // hot), first refetches.
    await requestFileSpans(second, 'thread-1');
    await requestFileSpans(first, 'thread-1');

    // The refetched insert must NOT evict the hot second entry: both
    // stay resident, over budget, bounded by the mounted working set.
    const stats = __diffSpanCacheStatsForTest();
    expect(stats.entries).toBe(2);
    expect(stats.bytes).toBeGreaterThan(DIFF_SPAN_CACHE_MAX_BYTES);
    expect(getSpansForLine(first, first.lines[0])).not.toBeNull();
    expect(getSpansForLine(second, second.lines[0])).not.toBeNull();

    // And the system is quiescent: further requests are cache hits.
    const calls = rpc.mock.calls.length;
    await requestFileSpans(first, 'thread-1');
    await requestFileSpans(second, 'thread-1');
    expect(rpc).toHaveBeenCalledTimes(calls);
  });

  it('keeps a single over-budget entry resident instead of self-evicting', async () => {
    const runPairs = Math.ceil((DIFF_SPAN_CACHE_MAX_BYTES * 1.5) / 8);
    const file = makeFile('src/huge.ts', ['const h = 1;']);
    setBindingMock('HighlightPatch', async () => hugeResult(file, runPairs));

    await requestFileSpans(file, 'thread-1');

    // Self-evicting the fresh insert would loop forever between insert
    // and the eviction-triggered re-request.
    expect(__diffSpanCacheStatsForTest().entries).toBe(1);
    expect(getSpansForLine(file, file.lines[0])).not.toBeNull();
  });
});

describe('adoptDiffSpanOwner', () => {
  // Materialization swaps the row in place: switch and close evict the id
  // the pane holds, and after this transition that is the REAL row. Without
  // the rename the placeholder's entries would name an id nothing ever
  // evicts again.
  it('hands a placeholder\'s entries to the row it materialized into', async () => {
    const file = makeFile('src/adopt.ts', ['const a = 1;']);
    const primed = setBindingMock('HighlightPatchWithContext', async () => keywordResult(file));
    const placeholderId = 'draft:pane-1:project-1:chat:1700000000000';

    await requestFileSpans(file, placeholderId, workspaceContext);
    expect(primed).toHaveBeenCalledTimes(1);

    adoptDiffSpanOwner(placeholderId, 'thread-real');

    // The entry is untouched — the key is the workspace subject, which
    // materializing a row does not change, so the remounted review
    // companion reads it back without a refetch.
    expect(getSpansForLine(file, file.lines[2], workspaceContext)).not.toBeNull();
    await requestFileSpans(file, 'thread-real', workspaceContext);
    expect(primed).toHaveBeenCalledTimes(1);

    // The placeholder id owns nothing now: evicting it is a no-op.
    evictDiffSpansForThread(placeholderId);
    expect(getSpansForLine(file, file.lines[2], workspaceContext)).not.toBeNull();

    // And the real row's eviction frees what the placeholder requested.
    evictDiffSpansForThread('thread-real');
    expect(getSpansForLine(file, file.lines[2], workspaceContext)).toBeNull();
    expect(__diffSpanCacheStatsForTest().ownerKeys).toBe(0);
  });

  it('refuses an empty id on either side', () => {
    expect(() => adoptDiffSpanOwner('', 'thread-real')).toThrow(/empty owner id/);
    expect(() => adoptDiffSpanOwner('draft:x', '')).toThrow(/empty owner id/);
  });
});

describe('evictDiffSpansForThread', () => {
  it('drops entries owned solely by the thread and keeps shared ones until the last owner leaves', async () => {
    const solo = makeFile('src/solo.ts', ['const s = 1;']);
    const shared = makeFile('src/shared.ts', ['const sh = 2;']);
    setBindingMock('HighlightPatch', async (req: { path: string }) =>
      keywordResult(req.path === 'src/solo.ts' ? solo : shared),
    );

    await requestFileSpans(solo, 'thread-a');
    await requestFileSpans(shared, 'thread-a');
    await requestFileSpans(shared, 'thread-b');
    expect(__diffSpanCacheStatsForTest().entries).toBe(2);

    evictDiffSpansForThread('thread-a');
    expect(getSpansForLine(solo, solo.lines[2])).toBeNull();
    expect(getSpansForLine(shared, shared.lines[2])).not.toBeNull();

    evictDiffSpansForThread('thread-b');
    expect(getSpansForLine(shared, shared.lines[2])).toBeNull();
    expect(__diffSpanCacheStatsForTest().entries).toBe(0);
    expect(__diffSpanCacheStatsForTest().bytes).toBe(0);
    expect(__diffSpanCacheStatsForTest().ownerKeys).toBe(0);
  });

  it('bumps the generation when entries are removed so mounted consumers re-request', async () => {
    const file = makeFile('src/reload.ts', ['const r = 1;']);
    setBindingMock('HighlightPatch', async () => keywordResult(file));
    await requestFileSpans(file, 'thread-a');

    // Same-thread reload evicts while the
    // review companion stays mounted; the bump re-runs its request
    // effect.
    const before = diffSpanCacheGeneration();
    evictDiffSpansForThread('thread-a');
    expect(diffSpanCacheGeneration()).toBeGreaterThan(before);

    // No-op eviction does not churn the generation.
    const after = diffSpanCacheGeneration();
    evictDiffSpansForThread('thread-a');
    expect(diffSpanCacheGeneration()).toBe(after);
  });
});

describe('seedPayloadPatchSpans', () => {
  function seedFor(file: PatchFile, overrides: Partial<PatchSpanSeedWire> = {}): PatchSpanSeedWire {
    return {
      path: file.path,
      contentKey: contentKey(file.lines.map((l) => l.content).join('\n')),
      lines: file.lines.map((line) =>
        line.type === 'add' ? { r: [line.content.length - 1, 1] } : {},
      ),
      ...overrides,
    };
  }

  it('serves seeded spans synchronously with no RPC', async () => {
    const file = makeFile('src/seeded.ts', ['const s = 1;']);
    const rpc = setBindingMock('HighlightPatch', async () => keywordResult(file));

    await seedPayloadPatchSpans('thread-1', [seedFor(file)]);

    expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const s = 1;'.length, 1]);
    await requestFileSpans(file, 'thread-1');
    expect(rpc).not.toHaveBeenCalled();
  });

  it('bumps the generation so a consumer that rendered plain repaints', async () => {
    const file = makeFile('src/race.ts', ['const r = 1;']);
    const before = diffSpanCacheGeneration();
    await seedPayloadPatchSpans('thread-1', [seedFor(file)]);
    expect(diffSpanCacheGeneration()).toBeGreaterThan(before);
  });

  it('keeps an existing complete entry instead of churning identical spans', async () => {
    const file = makeFile('src/keep.ts', ['const k = 1;']);
    setBindingMock('HighlightPatch', async () => keywordResult(file));
    await requestFileSpans(file, 'thread-1');
    const landed = diffSpanCacheGeneration();

    await seedPayloadPatchSpans('thread-1', [seedFor(file)]);
    expect(diffSpanCacheGeneration()).toBe(landed);
    expect(getSpansForLine(file, file.lines[2])).not.toBeNull();
  });

  it('replaces an incomplete RPC entry like any retry result', async () => {
    const file = makeFile('src/retry.ts', ['const t = 1;']);
    setBindingMock('HighlightPatch', async () => ({ ...plainResult(file), incomplete: true }));
    await requestFileSpans(file, 'thread-1');
    expect(getSpansForLine(file, file.lines[2])?.r).toBeUndefined();

    await seedPayloadPatchSpans('thread-1', [seedFor(file)]);
    expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const t = 1;'.length, 1]);
  });

  it('a late incomplete flight never downgrades a complete seeded entry', async () => {
    const file = makeFile('src/late.ts', ['const l = 1;']);
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    setBindingMock('HighlightPatch', async () => {
      await gate;
      return { ...plainResult(file), incomplete: true };
    });

    // The request goes out; while it is in flight the seed lands
    // complete spans for the same content key.
    const flight = requestFileSpans(file, 'thread-1');
    await seedPayloadPatchSpans('thread-1', [seedFor(file)]);
    expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const l = 1;'.length, 1]);

    release();
    await flight;
    // Complete answer for a content-addressed key is final.
    expect(getSpansForLine(file, file.lines[2])?.r).toEqual(['const l = 1;'.length, 1]);
  });

  it('retains eviction epochs only for threads with a pending ingest', async () => {
    // No ingest awaiting the class table: eviction records nothing —
    // there is no in-flight registration to invalidate, and recording
    // would grow the map per evicted thread for the page's lifetime.
    evictDiffSpansForThread('thread-cold');
    expect(__diffSpanCacheStatsForTest().evictEpochs).toBe(0);

    resetSyntaxClassNamesForTest();
    const file = makeFile('src/epoch.ts', ['const p = 1;']);
    let releaseTable!: () => void;
    const tableGate = new Promise<void>((resolve) => { releaseTable = resolve; });
    setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
    setBindingMock('HighlightClassNames', async () => {
      await tableGate;
      return ['none', 'keyword'];
    });

    const ingest = seedPayloadPatchSpans('thread-1', [seedFor(file)]);
    // Churn on UNRELATED threads while thread-1's ingest awaits the
    // table must not accumulate: an epoch only invalidates ingests for
    // its own thread.
    evictDiffSpansForThread('thread-other-a');
    evictDiffSpansForThread('thread-other-b');
    expect(__diffSpanCacheStatsForTest().evictEpochs).toBe(0);
    evictDiffSpansForThread('thread-1');
    expect(__diffSpanCacheStatsForTest().evictEpochs).toBe(1);

    releaseTable();
    await ingest;
    // The thread's last pending ingest deletes its epoch on the way
    // out; the eviction still aborted the ingest's registration. The
    // eviction already swept this thread, so a post-await insert would
    // strand entries cleanup can no longer remove.
    expect(__diffSpanCacheStatsForTest().evictEpochs).toBe(0);
    expect(__diffSpanCacheStatsForTest().pendingIngestThreads).toBe(0);
    expect(__diffSpanCacheStatsForTest().entries).toBe(0);
    expect(__diffSpanCacheStatsForTest().ownerKeys).toBe(0);
  });

  // The between-test store reset lands while an ingest awaits the class
  // table: the first test leaves it parked, the second runs after the reset.
  const parked: { ingest?: Promise<void>; release?: () => void } = {};
  const fileA = makeFile('src/reset-stale.ts', ['const a = 1;']);
  const fileB = makeFile('src/reset-fresh.ts', ['const b = 1;']);

  it('parks an ingest on the class table across the test reset', () => {
    resetSyntaxClassNamesForTest();
    const tableGate = new Promise<void>((resolve) => { parked.release = resolve; });
    setBindingMock('HighlightClassNames', async () => {
      await tableGate;
      return ['none', 'keyword'];
    });
    parked.ingest = seedPayloadPatchSpans('thread-1', [seedFor(fileA)]);
    expect(__diffSpanCacheStatsForTest().pendingIngestThreads).toBe(1);
  });

  it('a pre-reset ingest neither repopulates the cache nor consumes a later count', async () => {
    const stale = parked.ingest!;
    // A post-reset ingest for the same thread: the stale continuation
    // must neither repopulate the reset cache nor consume this
    // ingest's pending count when it unwinds.
    const fresh = seedPayloadPatchSpans('thread-1', [seedFor(fileB)]);
    // The reset cleared the stale ingest's count; only fresh pends.
    expect(__diffSpanCacheStatsForTest().pendingIngestThreads).toBe(1);
    parked.release!();
    await Promise.all([stale, fresh]);
    expect(__diffSpanCacheStatsForTest().pendingIngestThreads).toBe(0);
    // Only the post-reset ingest landed entries.
    expect(__diffSpanCacheStatsForTest().entries).toBe(1);
    expect(getSpansForLine(fileB, fileB.lines[2])).not.toBeNull();
    expect(getSpansForLine(fileA, fileA.lines[2])).toBeNull();
  });

  it('never rejects when the class-table fetch fails', async () => {
    resetSyntaxClassNamesForTest();
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const file = makeFile('src/failed.ts', ['const f = 1;']);
    setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
    setBindingMock('HighlightClassNames', async () => {
      throw new Error('backend gone');
    });

    await expect(seedPayloadPatchSpans('thread-1', [seedFor(file)])).resolves.toBeUndefined();
    expect(__diffSpanCacheStatsForTest().entries).toBe(0);
    expect(warnSpy).toHaveBeenCalled();
    warnSpy.mockRestore();
  });

  it('registers thread ownership so eviction drops seeded entries', async () => {
    const file = makeFile('src/owned.ts', ['const o = 1;']);
    await seedPayloadPatchSpans('thread-1', [seedFor(file)]);
    expect(getSpansForLine(file, file.lines[2])).not.toBeNull();

    evictDiffSpansForThread('thread-1');
    expect(getSpansForLine(file, file.lines[2])).toBeNull();
    expect(__diffSpanCacheStatsForTest().entries).toBe(0);
  });

  it('skips malformed files and empty batches', async () => {
    const file = makeFile('src/bad.ts', ['const b = 1;']);
    await seedPayloadPatchSpans('thread-1', null);
    await seedPayloadPatchSpans('thread-1', []);
    await seedPayloadPatchSpans('thread-1', [
      seedFor(file, { path: undefined }),
      seedFor(file, { contentKey: undefined }),
      null as unknown as PatchSpanSeedWire,
    ]);
    expect(__diffSpanCacheStatsForTest().entries).toBe(0);
  });
});

describe('primed span upgrades (monotonic)', () => {
  function seedFor(file: PatchFile, overrides: Partial<PatchSpanSeedWire> = {}): PatchSpanSeedWire {
    return {
      path: file.path,
      contentKey: contentKey(file.lines.map((l) => l.content).join('\n')),
      lines: file.lines.map((line) =>
        line.type === 'add' ? { r: [1, 1] } : {},
      ),
      ...overrides,
    };
  }

  it('a primed seed replaces an unprimed RPC entry in place', async () => {
    const file = makeFile('src/up.svelte', ['const a = 1;']);
    setBindingMock('HighlightPatch', async () => keywordResult(file));
    await requestFileSpans(file, 'thread-1');
    // Unprimed RPC spans landed (full-width keyword run).
    expect(getSpansForLine(file, file.lines[2])?.r?.[0]).toBe(file.lines[2].content.length - 1);

    await seedPayloadPatchSpans('thread-1', [seedFor(file, { primed: true })]);
    // The primed seed's spans (1-byte run) replaced them — recolor, no refetch.
    expect(getSpansForLine(file, file.lines[2])?.r?.[0]).toBe(1);
  });

  it('an unprimed seed never downgrades a primed entry', async () => {
    const file = makeFile('src/keep.svelte', ['const k = 1;']);
    await seedPayloadPatchSpans('thread-1', [seedFor(file, { primed: true })]);
    expect(getSpansForLine(file, file.lines[2])?.r?.[0]).toBe(1);

    await seedPayloadPatchSpans('thread-1', [
      seedFor(file, { lines: file.lines.map(() => ({})) }),
    ]);
    // Primed spans survive the equal-content unprimed seed.
    expect(getSpansForLine(file, file.lines[2])?.r?.[0]).toBe(1);
  });

  it('a complete primed base entry suppresses the scoped RPC entirely', async () => {
    const file = makeFile('src/skip.svelte', ['const s = 1;']);
    const scoped = setBindingMock('HighlightPatchWithContext', async () => keywordResult(file));
    const unprimed = setBindingMock('HighlightPatch', async () => keywordResult(file));
    await seedPayloadPatchSpans('thread-1', [seedFor(file, { primed: true })]);

    const context = { scope: 'edits', commitSHA: '', headSHA: '', workspace: WS, threadId: 'thread-1' };
    await requestFileSpans(file, 'thread-1', context);
    // The seed is the best possible answer for this content: a scoped
    // request could at most match it, and for a drifted file would come
    // back unprimed yet win read precedence over the primed base entry.
    expect(scoped).not.toHaveBeenCalled();
    expect(unprimed).not.toHaveBeenCalled();
    // The read side falls through the missing scoped entry to the base.
    expect(getSpansForLine(file, file.lines[2], context)?.r?.[0]).toBe(1);
  });

  it('pins mounted over-budget review files against LRU eviction without re-touching', async () => {
    const runPairs = Math.ceil((DIFF_SPAN_CACHE_MAX_BYTES * 0.55) / 8);
    const makeReview = (path: string, line: string) =>
      parseReviewFiles(`diff --git a/${path} b/${path}\n@@ -1,1 +1,1 @@\n+${line}`)[0];
    const fileA = makeReview('src/pin-a.ts', 'const a = 1;');
    const fileB = makeReview('src/pin-b.ts', 'const b = 2;');
    const fileC = makeReview('src/pin-c.ts', 'const c = 3;');
    setBindingMock('HighlightPatch', async () => ({
      lang: 'typescript',
      lines: [
        { r: Array.from({ length: runPairs * 2 }, (_, i) => (i % 2 === 0 ? 1 : 1)) },
        {},
        {},
      ],
      truncated: false,
    }));

    const unpinA = retainReviewFileSpanPin(fileA);
    const unpinB = retainReviewFileSpanPin(fileB);
    const unpinC = retainReviewFileSpanPin(fileC);
    try {
      await requestReviewFileSpans(fileA, 'thread-1');
      await requestReviewFileSpans(fileB, 'thread-1');
      // Inserting C exceeds DIFF_SPAN_CACHE_MAX_BYTES, yet pinned A and B stay resident.
      await requestReviewFileSpans(fileC, 'thread-1');
      expect(getSpansForReviewFile(fileA)).not.toBeNull();
      expect(getSpansForReviewFile(fileB)).not.toBeNull();
      expect(getSpansForReviewFile(fileC)).not.toBeNull();
    } finally {
      unpinA();
      unpinB();
      unpinC();
    }
  });

  it('needsReviewFileSpanRetry tracks missing primed entries and ignores oversized/empty files', async () => {
    const rawPatch = 'diff --git a/src/retry-primed.ts b/src/retry-primed.ts\n@@ -1,1 +1,1 @@\n+const x = 1;';
    const [reviewFile] = parseReviewFiles(rawPatch);
    const [patchFile] = parsePatchFiles(rawPatch);
    const context = { scope: 'workspace', commitSHA: '', headSHA: '', workspace: WS };

    // Unprimed base exists (e.g. from an inline chat diff), scoped primed entry does not yet exist.
    setBindingMock('HighlightPatch', async () => keywordResult(patchFile));
    await requestFileSpans(patchFile, 'thread-1');
    expect(getSpansForReviewFile(reviewFile, context)).not.toBeNull();
    expect(needsReviewFileSpanRetry(reviewFile, context)).toBe(true);

    // Once the primed entry lands, retry subscription drops.
    setBindingMock('HighlightPatchWithContext', async () => ({ ...keywordResult(patchFile), primed: true }));
    await requestReviewFileSpans(reviewFile, 'thread-1', context);
    expect(needsReviewFileSpanRetry(reviewFile, context)).toBe(false);

    // Oversized files never request spans and never need retry subscription.
    const oversized = {
      ...reviewFile,
      body: Object.create(reviewFile.body, {
        textSize: { value: HIGHLIGHT_MAX_PATCH_CHARS + 1 },
      }) as typeof reviewFile.body,
    };
    expect(needsReviewFileSpanRetry(oversized, context)).toBe(false);
  });
});
