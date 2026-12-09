import { describe, expect, it } from 'vitest';
import { flushSync } from 'svelte';
import { waitFor } from '@testing-library/svelte';
import { setBindingMock } from '../../test/mocks/bindings-app';
import {
  clearItemProjectionSourcesForThread,
  readItemProjectionSource,
  requestItemProjectionSource,
  retainItemProjectionSource,
  retryItemProjectionSource,
  trimItemProjectionSources,
} from './itemProjectionSource.svelte';

describe('itemProjectionSource', () => {
  it('discards in-flight responses and rejections after clear when no holders remain', async () => {
    let resolveDeferred!: (v: unknown) => void;
    let rejectDeferred!: (e: Error) => void;
    let call = 0;
    setBindingMock('GetThreadItemProjectionSource', () => {
      call += 1;
      if (call === 1) {
        return new Promise((resolve) => {
          resolveDeferred = resolve;
        });
      }
      return new Promise((_resolve, reject) => {
        rejectDeferred = reject;
      });
    });

    const releaseSuccess = retainItemProjectionSource('t-clear', 'item-ok', 1);
    requestItemProjectionSource('t-clear', 'item-ok', 1);
    releaseSuccess();
    clearItemProjectionSourcesForThread('t-clear');
    resolveDeferred({ itemId: 'item-ok', payloadMeta: '{"small":true}', payloadPreviewSpans: '' });
    await Promise.resolve();
    await Promise.resolve();
    expect(readItemProjectionSource('t-clear', 'item-ok', 1).source).toBeNull();

    const releaseErr = retainItemProjectionSource('t-clear', 'item-err', 1);
    requestItemProjectionSource('t-clear', 'item-err', 1);
    releaseErr();
    clearItemProjectionSourcesForThread('t-clear');
    rejectDeferred(new Error('late transport error'));
    await Promise.resolve();
    await Promise.resolve();
    expect(readItemProjectionSource('t-clear', 'item-err', 1).error).toBeNull();
  });

  it('preserves deferred eviction across multiple holders of the same key', async () => {
    setBindingMock('GetThreadItemProjectionSource', async () => ({
      itemId: 'shared-item',
      payloadMeta: '{"ok":true}',
      payloadPreviewSpans: '',
    }));

    const releaseHolder1 = retainItemProjectionSource('t-multi', 'shared-item', 1);
    requestItemProjectionSource('t-multi', 'shared-item', 1);
    await waitFor(() => {
      expect(readItemProjectionSource('t-multi', 'shared-item', 1).source).not.toBeNull();
    });
    clearItemProjectionSourcesForThread('t-multi');
    const releaseHolder2 = retainItemProjectionSource('t-multi', 'shared-item', 1);
    releaseHolder1();
    expect(readItemProjectionSource('t-multi', 'shared-item', 1).source).not.toBeNull();
    releaseHolder2();
    expect(readItemProjectionSource('t-multi', 'shared-item', 1).source).toBeNull();
  });

  it('preserves deferred eviction across retries triggered after a sibling thread clear', async () => {
    let resolveRetryA!: (v: unknown) => void;
    let resolveRetryB!: (v: unknown) => void;
    let retryAttempt = 0;
    setBindingMock('GetThreadItemProjectionSource', () => {
      retryAttempt += 1;
      if (retryAttempt === 1 || retryAttempt === 3) {
        return Promise.reject(new Error('transient'));
      }
      if (retryAttempt === 2) {
        return new Promise((resolve) => {
          resolveRetryA = resolve;
        });
      }
      return new Promise((resolve) => {
        resolveRetryB = resolve;
      });
    });

    const releaseRetryA = retainItemProjectionSource('t-retry', 'item-a', 1);
    requestItemProjectionSource('t-retry', 'item-a', 1);
    await waitFor(() => {
      expect(readItemProjectionSource('t-retry', 'item-a', 1).error).toBe('transient');
    });
    clearItemProjectionSourcesForThread('t-retry');
    retryItemProjectionSource('t-retry', 'item-a', 1);
    releaseRetryA();
    resolveRetryA({ itemId: 'item-a', payloadMeta: '{"recovered":true}', payloadPreviewSpans: '' });
    await Promise.resolve();
    await Promise.resolve();
    expect(readItemProjectionSource('t-retry', 'item-a', 1).source).toBeNull();

    const releaseRetryB = retainItemProjectionSource('t-retry', 'item-b', 1);
    requestItemProjectionSource('t-retry', 'item-b', 1);
    await waitFor(() => {
      expect(readItemProjectionSource('t-retry', 'item-b', 1).error).toBe('transient');
    });
    clearItemProjectionSourcesForThread('t-retry');
    retryItemProjectionSource('t-retry', 'item-b', 1);
    resolveRetryB({ itemId: 'item-b', payloadMeta: '{"recovered":true}', payloadPreviewSpans: '' });
    await waitFor(() => {
      expect(readItemProjectionSource('t-retry', 'item-b', 1).source).not.toBeNull();
    });
    releaseRetryB();
    expect(readItemProjectionSource('t-retry', 'item-b', 1).source).toBeNull();
  });

  it('wakes only the readers of the key that changed', async () => {
    const answers = new Map<string, (value: unknown) => void>();
    setBindingMock('GetThreadItemProjectionSource', (_threadId: string, itemId: string) =>
      new Promise((resolve) => { answers.set(itemId, resolve); }));
    const land = async (itemId: string) => {
      answers.get(itemId)!({ itemId, payloadMeta: `{"${itemId}":true}`, payloadPreviewSpans: '' });
      await waitFor(() => expect(readItemProjectionSource('t-keys', itemId, 1).source).not.toBeNull());
      flushSync();
    };

    const releaseB = retainItemProjectionSource('t-keys', 'item-b', 1);
    requestItemProjectionSource('t-keys', 'item-b', 1);
    await land('item-b');

    let residentRuns = 0;
    let idleRuns = 0;
    const stop = $effect.root(() => {
      $effect(() => {
        readItemProjectionSource('t-keys', 'item-b', 1);
        residentRuns += 1;
      });
      const idle = $derived(readItemProjectionSource('t-keys', 'item-c', 1));
      $effect(() => {
        void idle;
        idleRuns += 1;
      });
    });
    try {
      flushSync();
      expect([residentRuns, idleRuns]).toEqual([1, 1]);

      // Another key starts loading, lands, is released and trimmed, and its
      // thread is cleared: neither reader wakes.
      const releaseA = retainItemProjectionSource('t-keys', 'item-a', 1);
      requestItemProjectionSource('t-keys', 'item-a', 1);
      flushSync();
      expect(readItemProjectionSource('t-keys', 'item-a', 1).loading).toBe(true);
      await land('item-a');
      releaseA();
      trimItemProjectionSources(1, 1);
      flushSync();
      expect(readItemProjectionSource('t-keys', 'item-a', 1).source).toBeNull();
      clearItemProjectionSourcesForThread('t-other');
      flushSync();
      expect([residentRuns, idleRuns]).toEqual([1, 1]);

      // Its own key still wakes the resident reader, and states are stable.
      expect(readItemProjectionSource('t-keys', 'item-b', 1)).toBe(readItemProjectionSource('t-keys', 'item-b', 1));
      expect(readItemProjectionSource('t-keys', 'item-c', 1)).toBe(readItemProjectionSource('t-keys', 'item-d', 1));
      releaseB();
      clearItemProjectionSourcesForThread('t-keys');
      flushSync();
      expect(residentRuns).toBe(2);
      expect(readItemProjectionSource('t-keys', 'item-b', 1).source).toBeNull();
    } finally {
      stop();
    }
  });
});
