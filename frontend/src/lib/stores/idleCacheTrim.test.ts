import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest';
import { registerIdleCacheTrimmer, trimColdCaches } from './idleCacheTrim';
import {
  acquireCachedHtmlFragment,
  htmlFragmentCacheStats,
} from '../markdown/render/htmlFragmentCache';
import {
  acquireMediaBlob,
  mediaBlobCacheStats,
} from '../utils/mediaBlobCache';
import {
  writePayloadCache,
  payloadCacheStats,
} from '../utils/payloadDataCache';
import {
  parseJsonObject,
  parseJsonObjectCacheStats,
} from '../utils/parseJsonObject';
import {
  seedFinalBlockSpans,
  codeSpanCacheStats,
} from './codeSpanCache';
import {
  readItemProjectionSource,
  requestItemProjectionSource,
  retainItemProjectionSource,
} from './itemProjectionSource.svelte';
import { setFrontendDiagnosticObserverForTest } from '../utils/frontendErrorCapture';
import { parsePatchFilesCached, parsePatchCacheStats } from '../utils/patchFiles';
import { setThreadSizePriors, sizePriorsStats } from '../utils/virtual/priors';
import { threadItemCache } from './threadItemCache';
import { ABSORBED_AFTER_MEMBER_RULE } from '../utils/activityRunSpans';
import { patchTextEvictableChunks, setPatchTextBudgetForTest } from '../utils/patchMemory.svelte';
import { streamPatch } from '../../test/helpers/streamedPatch';
const reportFrontendDiagnostic = vi.fn();
import { setBindingMock } from '../../test/mocks/bindings-app';


describe('idleCacheTrim', () => {
  afterEach(() => {
    vi.mocked(reportFrontendDiagnostic).mockClear();
    vi.restoreAllMocks();
  });

  it('releases cold unretained caches while keeping retained media and open projection sources intact', async () => {
    acquireCachedHtmlFragment(document, '<p>cached fragment</p>');
    expect(htmlFragmentCacheStats(document).entries).toBe(1);

    let urlSeq = 0;
    const createdUrls: string[] = [];
    const revokedUrls: string[] = [];
    vi.spyOn(URL, 'createObjectURL').mockImplementation(() => {
      const url = `blob:test-media-${++urlSeq}`;
      createdUrls.push(url);
      return url;
    });
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation((url) => {
      revokedUrls.push(String(url));
    });

    const retainedUrl = URL.createObjectURL(new Blob(['retained'], { type: 'image/png' }));
    const coldUrl = URL.createObjectURL(new Blob(['cold'], { type: 'image/png' }));
    const blob = new Blob(['x'.repeat(2048)], { type: 'image/png' });
    const retainedHandle = acquireMediaBlob('retained-key', async () => ({
      url: retainedUrl,
      mimeType: 'image/png',
      blob,
    }));
    const coldHandle = acquireMediaBlob('cold-key', async () => ({
      url: coldUrl,
      mimeType: 'image/png',
      blob,
    }));
    await Promise.all([retainedHandle.value, coldHandle.value]);
    coldHandle.release();
    expect(mediaBlobCacheStats().entries).toBe(2);

    // Recovered projection source over the 512 KiB idle trim budget: retained
    // while open, evicted once released.
    const bigMeta = JSON.stringify({ input: { text: 'p'.repeat(600 * 1024) } });
    setBindingMock('GetThreadItemProjectionSource', async () => ({
      meta: bigMeta,
      payloadMeta: '',
      payloadPreviewSpans: '',
    }));
    const releaseProjection = retainItemProjectionSource('t-open', 'item-open', 1);
    requestItemProjectionSource('t-open', 'item-open', 1);
    await vi.waitFor(() => {
      expect(readItemProjectionSource('t-open', 'item-open', 1).source?.meta).toBe(bigMeta);
    });

    for (let i = 0; i < 6; i++) {
      writePayloadCache(`t${i}`, `p${i}`, 1, {
        chunks: ['a'.repeat(1024 * 1024)],
        hasFullChunks: true,
        totalSize: 1024 * 1024,
        isComplete: true,
        loadedBytes: 1024 * 1024,
      });
    }
    expect(payloadCacheStats().bytes).toBeGreaterThan(2 * 1024 * 1024);

    for (let i = 0; i < 200; i++) {
      parseJsonObject(JSON.stringify({ idx: i, pad: 'z'.repeat(16) }));
    }
    expect(parseJsonObjectCacheStats().entries).toBe(200);

    for (let i = 0; i < 100; i++) {
      seedFinalBlockSpans('ts', `k${i}`, [{ r: [0, 4, 1] }]);
    }
    expect(codeSpanCacheStats().entries).toBe(100);

    const extra = vi.fn();
    const unregister = registerIdleCacheTrimmer(extra);
    try {
      trimColdCaches();

      // Exact identity proof: cold URL revoked, retained URL untouched, and
      // reacquiring retained-key hits the surviving cache without invoking loader.
      expect(revokedUrls).toEqual([coldUrl]);
      expect(createdUrls).toEqual([retainedUrl, coldUrl]);
      const reacquired = acquireMediaBlob(
        'retained-key',
        async (): Promise<{ url: string; mimeType: string; blob: Blob }> => {
          throw new Error('retained media entry was evicted');
        },
      );
      const resolved = await reacquired.value;
      expect(resolved.url).toBe(retainedUrl);
      reacquired.release();

      // Open 600 KiB recovered projection source survives idle trim while retained.
      expect(readItemProjectionSource('t-open', 'item-open', 1).source?.meta).toBe(bigMeta);
    } finally {
      unregister();
      retainedHandle.release();
      releaseProjection();
    }

    // Once released, the next idle trim evicts the 600 KiB projection entry.
    trimColdCaches();
    expect(readItemProjectionSource('t-open', 'item-open', 1).source).toBeNull();

    expect(htmlFragmentCacheStats(document).entries).toBe(0);
    expect(mediaBlobCacheStats().entries).toBe(0);
    expect(revokedUrls).toEqual([coldUrl, retainedUrl]);
    expect(payloadCacheStats().bytes).toBeLessThanOrEqual(2 * 1024 * 1024);
    expect(parseJsonObjectCacheStats().entries).toBeLessThanOrEqual(128);
    expect(codeSpanCacheStats().entries).toBeLessThanOrEqual(64);
    expect(extra).toHaveBeenCalledTimes(1);
  });

  it('bounds zero-length payload entries on both writes and idle trim', () => {
    for (let i = 0; i < 600; i++) {
      writePayloadCache('t-empty', `p-${i}`, 1, {
        chunks: [''],
        hasFullChunks: true,
        totalSize: 0,
        isComplete: true,
        loadedBytes: 0,
      });
    }
    expect(payloadCacheStats().entries).toBeLessThanOrEqual(512);

    trimColdCaches();
    expect(payloadCacheStats().entries).toBeLessThanOrEqual(128);
  });

  it('a hidden trim empties the caches a remount rebuilds synchronously, and keeps the idle floor of the rest', () => {
    function fill(): void {
      for (let i = 0; i < 8; i++) {
        writePayloadCache('t-h', `p${i}`, 1, {
          chunks: ['a'.repeat(1024)],
          hasFullChunks: true,
          totalSize: 1024,
          isComplete: true,
          loadedBytes: 1024,
        });
        parseJsonObject(JSON.stringify({ hidden: i }));
        seedFinalBlockSpans('ts', `hidden-${i}`, [{ r: [0, 4, 1] }]);
        parsePatchFilesCached(`--- a/f${i}\n+++ b/f${i}\n@@ -1 +1 @@\n-a\n+b\n`);
        setThreadSizePriors(`thread-${i}`, { width: 800, typography: 'f15' }, {
          expansionSig: '',
          rows: new Map([['row', 20]]),
        });
        threadItemCache.set(`thread-${i}`, {
          items: [],
          oldestLoadedTurnIndex: null,
          newestLoadedTurnIndex: null,
          hasMoreHistory: false,
          hasMoreNewer: false,
          latestSettledTurn: null,
          activityRunRule: ABSORBED_AFTER_MEMBER_RULE,
        });
      }
    }
    const modes: string[] = [];
    const unregister = registerIdleCacheTrimmer((mode) => {
      modes.push(mode);
    });
    // A diff past the patch-text budget keeps its handle and evictable text.
    setPatchTextBudgetForTest(1600);
    const lines: string[] = [];
    for (let file = 0; file < 20; file++) {
      lines.push(`diff --git a/f${file}.ts b/f${file}.ts`, `--- a/f${file}.ts`, `+++ b/f${file}.ts`, '@@ -1,0 +1,6 @@');
      for (let line = 0; line < 6; line++) lines.push(`+${file}:${line}`.padEnd(15, '.'));
    }
    const diff = streamPatch(lines.join('\n') + '\n', 160);
    try {
      // A row shows the first file; the rest is text no row has shown.
      const shown = diff.files[0].body;
      for (let line = 0; line < shown.lineCount; line++) shown.text(line);
      const evictable = patchTextEvictableChunks();
      fill();
      trimColdCaches('idle');
      // Idle leaves review text alone: a reader holding still over a diff
      // would scroll into rows that read it back.
      expect(patchTextEvictableChunks()).toBe(evictable);
      expect(payloadCacheStats().entries).toBeGreaterThan(0);
      expect(parseJsonObjectCacheStats().entries).toBeGreaterThan(0);
      expect(codeSpanCacheStats().entries).toBeGreaterThan(0);
      expect(parsePatchCacheStats().entries).toBeGreaterThan(0);
      expect(sizePriorsStats().threads).toBe(2);
      expect(threadItemCache.size).toBe(1);

      const payloadIdle = payloadCacheStats();
      const codeSpansIdle = codeSpanCacheStats().entries;

      fill();
      trimColdCaches('hidden');
      expect(parseJsonObjectCacheStats()).toEqual({ entries: 0, bytes: 0 });
      expect(parsePatchCacheStats().entries).toBe(0);
      // Hidden gives up all of it, shown or not.
      expect(patchTextEvictableChunks()).toBe(0);
      expect(sizePriorsStats().threads).toBe(1);
      // A miss here paints a placeholder or plain text first: the same
      // floor as idle.
      expect(payloadCacheStats()).toEqual(payloadIdle);
      expect(codeSpanCacheStats().entries).toBe(codeSpansIdle);
      expect(threadItemCache.size).toBe(1);
      expect(modes).toEqual(['idle', 'hidden']);
    } finally {
      unregister();
      threadItemCache.clear();
      diff.parser.store.dispose();
      setPatchTextBudgetForTest(null);
    }
  });

  it('reports failing trimmers via frontend diagnostics and still runs remaining trimmers', () => {
    const failing = vi.fn(() => {
      throw new Error('trim boom');
    });
    const surviving = vi.fn();
    const unregFail = registerIdleCacheTrimmer(failing);
    const unregOk = registerIdleCacheTrimmer(surviving);
    try {
      trimColdCaches();
      expect(surviving).toHaveBeenCalledTimes(1);
      expect(reportFrontendDiagnostic).toHaveBeenCalledWith(
        '[idleCacheTrim] cache trimmer failed',
        expect.stringContaining('trim boom'),
      );
    } finally {
      unregFail();
      unregOk();
    }
  });
});

beforeEach(() => {
  reportFrontendDiagnostic.mockClear();
  setFrontendDiagnosticObserverForTest(reportFrontendDiagnostic);
});
