import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  __resetMediaBlobCacheForTest,
  __mediaBlobCacheKeysForTest,
  __setMediaBlobCacheLimitsForTest,
  acquireMediaBlob,
  discardMediaBlobs,
  mediaBlobCacheStats,
  rememberDecodedSize,
  type MediaBytes,
} from './mediaBlobCache';

/** Bytes that weigh only their file: not a raster image, so no pixels. */
function bytes(text: string, url = `blob:${text}`): MediaBytes {
  return { url, mimeType: 'application/octet-stream', blob: new Blob([text]) };
}

function png(text: string): MediaBytes {
  return { url: `blob:${text}`, mimeType: 'image/png', blob: new Blob([text]) };
}

/** A load whose settlement the test controls. */
function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe('the media blob cache', () => {
  beforeEach(() => {
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {});
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('runs one load for two acquires and answers a later acquire synchronously', async () => {
    const load = vi.fn(async () => bytes('a'));
    const first = acquireMediaBlob('k', load);
    const second = acquireMediaBlob('k', load);
    expect(first.settled).toBeUndefined();
    expect(await first.value).toBe(await second.value);
    expect(load).toHaveBeenCalledTimes(1);

    // The remount case: the bytes are there before the effect returns.
    const third = acquireMediaBlob('k', load);
    expect(third.settled).toBe(await first.value);
    expect(load).toHaveBeenCalledTimes(1);
    first.release();
    second.release();
    third.release();
  });

  it('does not memoize a failure', async () => {
    const load = vi.fn(async () => {
      throw new Error('nope');
    });
    await expect(acquireMediaBlob('k', load).value).rejects.toThrow('nope');
    await expect(acquireMediaBlob('k', load).value).rejects.toThrow('nope');
    expect(load).toHaveBeenCalledTimes(2);
  });

  it('evicts least recently used first, by bytes, and never a retained entry', async () => {
    __setMediaBlobCacheLimitsForTest({ maxBytes: 10 });
    const held = acquireMediaBlob('held', async () => bytes('12345'));
    await held.value;
    const dropped = acquireMediaBlob('dropped', async () => bytes('abcde'));
    await dropped.value;
    dropped.release();

    // 15 bytes against a budget of 10: the oldest unretained entry goes.
    await acquireMediaBlob('third', async () => bytes('vwxyz')).value;

    expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:abcde');
    expect(URL.revokeObjectURL).not.toHaveBeenCalledWith('blob:12345');
    // A dropped key loads again; a surviving one does not.
    const reload = vi.fn(async () => bytes('abcde'));
    await acquireMediaBlob('dropped', reload).value;
    expect(reload).toHaveBeenCalledTimes(1);
    expect(acquireMediaBlob('held', reload).settled).toBeDefined();
    expect(reload).toHaveBeenCalledTimes(1);
    held.release();
  });

  it('counts a displayed image\'s decoded pixels, and only its file once released', async () => {
    // 10x10 RGBA is 400 bytes beside a 5-byte file.
    const shown = acquireMediaBlob('shown', async (sized) => {
      sized({ width: 10, height: 10 });
      return png('12345');
    });
    await shown.value;
    expect(mediaBlobCacheStats().bytes).toBe(405);
    shown.release();
    expect(mediaBlobCacheStats().bytes).toBe(5);
    // Displayed again: the bitmap counts again.
    const again = acquireMediaBlob('shown', async () => {
      throw new Error('cached entry was reloaded');
    });
    expect(mediaBlobCacheStats().bytes).toBe(405);
    again.release();
    expect(mediaBlobCacheStats().bytes).toBe(5);
  });

  it('keeps many released screenshots a budget would hold only a few of while displayed', async () => {
    // Twenty 10x10 images: 8100 bytes displayed at once, 100 released,
    // against a 1000-byte budget.
    __setMediaBlobCacheLimitsForTest({ maxBytes: 1000 });
    for (let index = 0; index < 20; index++) {
      const handle = acquireMediaBlob(`shot-${index}`, async (sized) => {
        sized({ width: 10, height: 10 });
        return png(`${index}`.padStart(5, '0'));
      });
      await handle.value;
      handle.release();
    }
    expect(mediaBlobCacheStats()).toMatchObject({ entries: 20, bytes: 100 });
  });

  it('evicts released entries when displayed images pass the budget', async () => {
    __setMediaBlobCacheLimitsForTest({ maxBytes: 600 });
    const cold = acquireMediaBlob('cold', async () => bytes('cold!'));
    await cold.value;
    cold.release();
    const first = acquireMediaBlob('first', async (sized) => {
      sized({ width: 10, height: 10 });
      return png('12345');
    });
    await first.value;
    const second = acquireMediaBlob('second', async (sized) => {
      sized({ width: 10, height: 10 });
      return png('abcde');
    });
    await second.value;
    // 810 displayed: the released entry goes, the displayed ones stay.
    expect(__mediaBlobCacheKeysForTest()).toEqual(['first', 'second']);
    first.release();
    second.release();
    expect(mediaBlobCacheStats().bytes).toBe(10);
  });

  it('counts the served variant\'s pixels when a downscaled tier names them', async () => {
    const tier = acquireMediaBlob('tier', async (sized) => {
      sized({ width: 4000, height: 3000, pixels: 100 });
      return png('12345');
    });
    // The host still reserves the original's box.
    expect(await tier.sized).toEqual({ width: 4000, height: 3000 });
    await tier.value;
    expect(mediaBlobCacheStats().bytes).toBe(405);
    tier.release();
  });

  it('estimates an image of unknown size at four times its file, and counts no pixels for a fluid svg or a non-image', async () => {
    const unsized = acquireMediaBlob('unsized', async () => png('12345'));
    await unsized.value;
    expect(mediaBlobCacheStats().bytes).toBe(25);
    const fluid = acquireMediaBlob('fluid', async (sized) => {
      sized({ width: 4, height: 3, fluid: true });
      return { url: 'data:image/svg+xml;base64,AA==', mimeType: 'image/svg+xml', blob: new Blob(['<svg/>']) };
    });
    await fluid.value;
    expect(mediaBlobCacheStats().bytes).toBe(25 + 6 + 'data:image/svg+xml;base64,AA=='.length);
    unsized.release();
    fluid.release();
  });

  it('takes a discarded displayed image off the budget at once, and counts nothing at its release', async () => {
    const held = acquireMediaBlob('diff-9/a', async (sized) => {
      sized({ width: 10, height: 10 });
      return png('12345');
    });
    await held.value;
    discardMediaBlobs('diff-9/');
    expect(mediaBlobCacheStats().bytes).toBe(0);
    held.release();
    expect(mediaBlobCacheStats().bytes).toBe(0);
  });

  it('evicts on entry count whatever the entries weigh', async () => {
    __setMediaBlobCacheLimitsForTest({ maxEntries: 2 });
    for (const name of ['a', 'b', 'c']) {
      const handle = acquireMediaBlob(name, async () => bytes(name));
      await handle.value;
      handle.release();
    }
    expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:a');
    expect(URL.revokeObjectURL).not.toHaveBeenCalledWith('blob:b');
    expect(URL.revokeObjectURL).not.toHaveBeenCalledWith('blob:c');
  });

  it('counts a data URL beside its bytes and never revokes one', async () => {
    // 5 bytes of blob plus a 34-character data URL: 39 against a budget of
    // 40, so a second such entry evicts the first.
    __setMediaBlobCacheLimitsForTest({ maxBytes: 40 });
    const dataUrl = 'data:image/svg+xml;base64,PHN2Zy8+';
    expect(dataUrl).toHaveLength(34);
    const first = acquireMediaBlob('svg-a', async () => bytes('12345', dataUrl));
    await first.value;
    first.release();
    const second = acquireMediaBlob('svg-b', async () => bytes('abcde', dataUrl));
    await second.value;
    second.release();

    const reload = vi.fn(async () => bytes('12345', dataUrl));
    await acquireMediaBlob('svg-a', reload).value;
    expect(reload).toHaveBeenCalledTimes(1);
    expect(URL.revokeObjectURL).not.toHaveBeenCalled();
  });

  it('revokes a value that lands after its entry was dropped, rather than caching it', async () => {
    const pending = deferred<MediaBytes>();
    const handle = acquireMediaBlob('late', () => pending.promise);
    __resetMediaBlobCacheForTest();
    pending.resolve(bytes('late'));
    await handle.value;
    expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:late');
    expect(acquireMediaBlob('late', async () => bytes('again')).settled).toBeUndefined();
  });

  it('releases a holder once, however many times release is called', async () => {
    __setMediaBlobCacheLimitsForTest({ maxBytes: 1 });
    const a = acquireMediaBlob('a', async () => bytes('aa'));
    await a.value;
    const b = acquireMediaBlob('a', async () => bytes('aa'));
    a.release();
    a.release();
    // b still retains the entry, so the next entry's eviction pass skips it.
    const c = acquireMediaBlob('c', async () => bytes('cc'));
    await c.value;
    expect(URL.revokeObjectURL).not.toHaveBeenCalledWith('blob:aa');
    b.release();
    c.release();
  });

  it('discards a prefix\'s entries at once, a held one at its last release, and no other', async () => {
    const free = acquireMediaBlob('diff-1/a', async () => bytes('a1'));
    await free.value;
    free.release();
    const held = acquireMediaBlob('diff-1/b', async () => bytes('b1'));
    await held.value;
    const other = acquireMediaBlob('diff-2/a', async () => bytes('a2'));
    await other.value;
    other.release();
    discardMediaBlobs('diff-1/');
    // A held entry leaves the cache at once: no acquire of its key reaches
    // it, while its holder keeps showing it.
    expect(__mediaBlobCacheKeysForTest()).toEqual(['diff-2/a']);
    expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:a1');
    expect(URL.revokeObjectURL).not.toHaveBeenCalledWith('blob:b1');
    const again = acquireMediaBlob('diff-1/b', async () => bytes('b2'));
    expect(again.settled).toBeUndefined();
    expect((await again.value).url).toBe('blob:b2');
    again.release();
    held.release();
    expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:b1');
    expect(URL.revokeObjectURL).not.toHaveBeenCalledWith('blob:a2');
  });

  it('gives a held entry discarded while it loads to its holders, never to a later acquire, and revokes it at the last release', async () => {
    const pending = deferred<MediaBytes>();
    const held = acquireMediaBlob('diff-1/a', () => pending.promise);
    discardMediaBlobs('diff-1/');
    const fresh = acquireMediaBlob('diff-1/a', async () => bytes('fresh'));
    pending.resolve(bytes('stale'));
    expect((await held.value).url).toBe('blob:stale');
    expect((await fresh.value).url).toBe('blob:fresh');
    expect(URL.revokeObjectURL).not.toHaveBeenCalledWith('blob:stale');
    held.release();
    expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:stale');
    fresh.release();
  });

  describe('eviction at the last release', () => {
    it('drops an entry over the byte budget when its last holder releases it, not before', async () => {
      __setMediaBlobCacheLimitsForTest({ maxBytes: 4 });
      const handle = acquireMediaBlob('big', async () => bytes('12345'));
      await handle.value;
      expect(URL.revokeObjectURL).not.toHaveBeenCalled();
      expect(__mediaBlobCacheKeysForTest()).toEqual(['big']);
      handle.release();
      expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:12345');
      expect(mediaBlobCacheStats()).toMatchObject({ entries: 0, bytes: 0, objectURLs: 0 });
    });

    it('drops the oldest entries over the entry limit as their holders release them', async () => {
      __setMediaBlobCacheLimitsForTest({ maxEntries: 2 });
      const handles = ['a', 'b', 'c', 'd'].map((name) => acquireMediaBlob(name, async () => bytes(name)));
      await Promise.all(handles.map((handle) => handle.value));
      expect(URL.revokeObjectURL).not.toHaveBeenCalled();
      for (const handle of handles) handle.release();
      expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:a');
      expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:b');
      expect(__mediaBlobCacheKeysForTest()).toEqual(['c', 'd']);
    });

    it('waits for the second of two holders, counting a repeated release once', async () => {
      __setMediaBlobCacheLimitsForTest({ maxBytes: 4 });
      const first = acquireMediaBlob('big', async () => bytes('12345'));
      const second = acquireMediaBlob('big', async () => bytes('12345'));
      await first.value;
      first.release();
      first.release();
      expect(URL.revokeObjectURL).not.toHaveBeenCalled();
      expect(__mediaBlobCacheKeysForTest()).toEqual(['big']);
      second.release();
      second.release();
      expect(URL.revokeObjectURL).toHaveBeenCalledTimes(1);
      expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:12345');
      expect(__mediaBlobCacheKeysForTest()).toEqual([]);
    });

    it('drops an entry released while it loads when the cache is over its limit, and revokes its late value', async () => {
      __setMediaBlobCacheLimitsForTest({ maxEntries: 1 });
      const held = acquireMediaBlob('held', async () => bytes('held'));
      await held.value;
      const pending = deferred<MediaBytes>();
      const loading = acquireMediaBlob('loading', () => pending.promise);
      loading.release();
      expect(__mediaBlobCacheKeysForTest()).toEqual(['held']);
      pending.resolve(bytes('late'));
      expect((await loading.value).url).toBe('blob:late');
      expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:late');
      expect(URL.revokeObjectURL).not.toHaveBeenCalledWith('blob:held');
      held.release();
    });

    it('keeps an entry released while it loads under both limits', async () => {
      const pending = deferred<MediaBytes>();
      const loading = acquireMediaBlob('loading', () => pending.promise);
      loading.release();
      pending.resolve(bytes('kept'));
      await loading.value;
      expect(__mediaBlobCacheKeysForTest()).toEqual(['loading']);
      expect(URL.revokeObjectURL).not.toHaveBeenCalled();
    });

    it('revokes a discarded entry at its last release and leaves the cache alone', async () => {
      __setMediaBlobCacheLimitsForTest({ maxEntries: 1 });
      const other = acquireMediaBlob('other', async () => bytes('other'));
      await other.value;
      const discarded = acquireMediaBlob('diff-1/a', async () => bytes('gone'));
      await discarded.value;
      discardMediaBlobs('diff-1/');
      discarded.release();
      expect(URL.revokeObjectURL).toHaveBeenCalledTimes(1);
      expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:gone');
      expect(__mediaBlobCacheKeysForTest()).toEqual(['other']);
      other.release();
      expect(URL.revokeObjectURL).toHaveBeenCalledTimes(1);
    });
  });

  it('never remembers what an svg decoded at', () => {
    for (const mimeType of ['image/svg+xml', 'IMAGE/SVG+XML; charset=utf-8']) {
      const svg = { mimeType, width: 0, height: 0 };
      rememberDecodedSize(svg, { naturalWidth: 267, naturalHeight: 150 } as HTMLImageElement);
      expect(svg).toEqual({ mimeType, width: 0, height: 0 });
    }
  });

  it('remembers a decoded size only while the size is unknown', () => {
    const size = { mimeType: 'image/png', width: 0, height: 0 };
    const img = { naturalWidth: 120, naturalHeight: 80 } as HTMLImageElement;
    rememberDecodedSize(size, img);
    expect(size).toEqual({ mimeType: 'image/png', width: 120, height: 80 });
    rememberDecodedSize(size, { naturalWidth: 1, naturalHeight: 1 } as HTMLImageElement);
    expect(size).toEqual({ mimeType: 'image/png', width: 120, height: 80 });
    const unknown = { mimeType: 'image/png', width: 0, height: 0 };
    rememberDecodedSize(unknown, { naturalWidth: 0, naturalHeight: 0 } as HTMLImageElement);
    expect(unknown).toEqual({ mimeType: 'image/png', width: 0, height: 0 });
  });
});
