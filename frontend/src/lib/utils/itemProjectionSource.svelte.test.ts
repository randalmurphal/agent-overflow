import { describe, expect, it } from 'vitest';
import { waitFor } from '@testing-library/svelte';
import { setBindingMock } from '../../test/mocks/bindings-app';
import {
  clearItemProjectionSourcesForThread,
  readItemProjectionSource,
  requestItemProjectionSource,
  retainItemProjectionSource,
  retryItemProjectionSource,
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
});
