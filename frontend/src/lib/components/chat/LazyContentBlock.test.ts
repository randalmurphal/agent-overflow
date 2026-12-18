import { describe, expect, it } from 'vitest';
import { render, fireEvent } from '@testing-library/svelte';
import { makeItem } from '../../../test/helpers/chat';
import { createThreadPane } from '../../stores/thread.svelte';
import { mount, unmount } from 'svelte';
import LazyContentBlock from './LazyContentBlock.svelte';
import { getBindingMock, setBindingMock } from '../../../test/mocks/bindings-app';
import { MAX_INLINE_BYTES } from '../../utils/inlineThreshold';
import { compactPayloadVersion, DEFAULT_PAYLOAD_CHUNK_BYTES, DEFAULT_PAYLOAD_PREVIEW_BYTES } from '../../stores/payloadExpansion.svelte';

describe('<LazyContentBlock>', () => {

  it('keeps expansion with the owning registry when a pane id is reused', async () => {
    const first = createThreadPane({ paneId: 'same' });
    const next = createThreadPane({ paneId: 'same' });
    const props = { pane: first, threadId: 'thread-1', payloadId: 'p1', preview: 'x'.repeat(MAX_INLINE_BYTES + 1) };
    setBindingMock('GetPayloadPreview', async () => ({
      data: 'body', nextOffset: 4, totalSize: 4, isComplete: true,
    }));
    const { getByTestId, findByTestId, rerender } = render(LazyContentBlock, { props });
    await fireEvent.click(getByTestId('lazy-content-toggle'));
    expect((await findByTestId('lazy-content-preview')).textContent).toBe('body');
    await rerender({ ...props, pane: next });
    expect(getByTestId('lazy-content-toggle').getAttribute('aria-expanded')).toBe('false');
    await rerender(props);
    expect((await findByTestId('lazy-content-preview')).textContent).toBe('body');
  });

  it('refreshes an open payload in place while its mounted row outlives pruning', async () => {
    const pane = createThreadPane();
    const props = { pane, threadId: 'thread-1', payloadId: 'p1', preview: 'x'.repeat(MAX_INLINE_BYTES + 1) };
    const item = makeItem({ threadId: props.threadId, payloadId: props.payloadId });
    pane.upsertItem(item);
    let data = 'original body';
    setBindingMock('GetPayloadPreview', async () => ({
      data, nextOffset: data.length, totalSize: data.length, isComplete: true,
    }));
    const { getByTestId, findByText, rerender, unmount } = render(LazyContentBlock, { props });
    await fireEvent.click(getByTestId('lazy-content-toggle'));
    await findByText(data);
    pane.pruneRowUiState({ itemIds: new Set(), payloads: new Set(), groupKeys: new Set() });
    data = 'updated body';
    await rerender({ ...props, preview: 'new ' + props.preview });
    expect(getByTestId('lazy-content-toggle').getAttribute('aria-expanded')).toBe('true');
    await findByText(data);
    expect(getBindingMock('GetPayloadPreview')).toHaveBeenCalledTimes(2);
    expect(pane.hasUserExpansionWithin([item.id])).toBe(true);
    unmount();
    expect(pane.hasUserExpansionWithin([item.id])).toBe(false);
  });

  it('releases a row removed before its first mount flush', async () => {
    const pane = createThreadPane();
    const item = makeItem({ payloadId: 'p1' });
    pane.upsertItem(item);
    const preview = 'x'.repeat(MAX_INLINE_BYTES + 1);
    setBindingMock('GetPayloadPreview', async () => ({
      data: 'body', nextOffset: 4, totalSize: 4, isComplete: true,
    }));
    const seed = pane.retainExpansionStateForPayload('p1', item.threadId, { payloadVersion: compactPayloadVersion(preview) });
    await seed.handle.expand().finally(seed.release);
    const app = mount(LazyContentBlock, {
      target: document.createElement('div'),
      props: { pane, threadId: item.threadId, payloadId: 'p1', preview },
    });
    await unmount(app);
    expect(pane.hasUserExpansionWithin([item.id])).toBe(true);
    pane.pruneRowUiState({ itemIds: new Set(), payloads: new Set(), groupKeys: new Set() });
    expect(pane.hasUserExpansionWithin([item.id])).toBe(false);
  });

  it('renders the preview verbatim and no toggle when preview is short', () => {
    const { getByTestId, queryByTestId } = render(LazyContentBlock, {
      props: { payloadId: 'p1', preview: 'small preview' },
    });
    expect(getByTestId('lazy-content-preview').textContent).toBe('small preview');
    expect(queryByTestId('lazy-content-toggle')).toBeNull();
  });

  // Without a payloadId there's nothing to fetch, so the component falls
  // back to pure truncation and hides the affordance.
  it.each([
    ['short', 'small preview'],
    ['oversized', 'a'.repeat(MAX_INLINE_BYTES + 1)],
  ])('omits the toggle when the preview is %s and payloadId is absent', (_name, preview) => {
    const { queryByTestId } = render(LazyContentBlock, {
      props: { payloadId: undefined, preview },
    });
    expect(queryByTestId('lazy-content-toggle')).toBeNull();
  });

  it('truncates an oversized preview to MAX_INLINE_BYTES plus ellipsis', () => {
    const preview = 'a'.repeat(MAX_INLINE_BYTES + 500);
    const { getByTestId } = render(LazyContentBlock, {
      props: { payloadId: 'p1', preview },
    });
    const node = getByTestId('lazy-content-preview');
    expect(node.textContent?.length).toBe(MAX_INLINE_BYTES + 1);
    expect(node.textContent?.endsWith('…')).toBe(true);
  });

  it('shows the "Show all" button when preview is oversized and payloadId is present', () => {
    const preview = 'a'.repeat(MAX_INLINE_BYTES + 1);
    const { getByTestId } = render(LazyContentBlock, {
      props: { payloadId: 'p1', preview },
    });
    const toggle = getByTestId('lazy-content-toggle');
    expect(toggle.textContent?.trim()).toBe('Show all');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
  });

  it('links the toggle to the body it reveals (aria-controls)', async () => {
    // The disclosure contract (utils/activityRunClip.ts): an enclosing
    // activity run finds expandable bodies through `aria-expanded` +
    // `aria-controls`, so a toggle without the link would silently opt this
    // body out of the run's height cap. The body wraps BOTH states — the
    // preview is its collapsed baseline.
    setBindingMock('GetPayloadPreview', async () => ({
      data: 'PREVIEW BODY',
      totalSize: 12,
      isComplete: true,
    }));
    const preview = 'a'.repeat(MAX_INLINE_BYTES + 1);
    const { container, findByTestId, getByTestId } = render(LazyContentBlock, {
      props: { threadId: 'thread-1', payloadId: 'p1', preview },
    });

    const toggle = getByTestId('lazy-content-toggle');
    const controls = toggle.getAttribute('aria-controls');
    expect(controls).toBeTruthy();
    const body = container.querySelector(`[id="${controls}"]`);
    expect(body).not.toBeNull();
    expect(body!.contains(getByTestId('lazy-content-preview'))).toBe(true);

    await fireEvent.click(toggle);
    expect(body!.contains(await findByTestId('lazy-content-preview'))).toBe(true);
  });

  it('uses the custom label for the expand button', () => {
    const preview = 'a'.repeat(MAX_INLINE_BYTES + 1);
    const { getByTestId } = render(LazyContentBlock, {
      props: { payloadId: 'p1', preview, label: 'Expand output' },
    });
    expect(getByTestId('lazy-content-toggle').textContent?.trim()).toBe('Expand output');
  });

  it('does not call payload bindings on mount — only on click', () => {
    const preview = setBindingMock('GetPayloadPreview', async () => ({
      data: 'PREVIEW',
      totalSize: 12,
      isComplete: true,
    }));
    const full = setBindingMock('GetPayloadChunk', async () => ({
      data: 'FULL BODY',
      offset: 7,
      nextOffset: 9,
      totalSize: 9,
      isComplete: true,
    }));
    render(LazyContentBlock, {
      props: { threadId: 'thread-1', payloadId: 'p1', preview: 'a'.repeat(MAX_INLINE_BYTES + 1) },
    });
    expect(preview).not.toHaveBeenCalled();
    expect(full).not.toHaveBeenCalled();
  });

  it('fetches the preview on expand and the full body only when requested', async () => {
    setBindingMock('GetPayloadPreview', async () => ({
      data: 'PREVIEW BODY',
      nextOffset: 'PREVIEW BODY'.length,
      totalSize: 64 * 1024,
      isComplete: false,
    }));
    setBindingMock('GetPayloadChunk', async () => ({
      data: 'FULL BODY CONTENT',
      offset: 'PREVIEW BODY'.length,
      nextOffset: 'FULL BODY CONTENT'.length,
      totalSize: 'FULL BODY CONTENT'.length,
      isComplete: true,
    }));
    const preview = 'a'.repeat(MAX_INLINE_BYTES + 1);
    const { findByTestId, getByTestId } = render(LazyContentBlock, {
      props: { threadId: 'thread-1', payloadId: 'p1', preview },
    });

    const toggle = getByTestId('lazy-content-toggle');
    await fireEvent.click(toggle);

    expect(getBindingMock('GetPayloadPreview')).toHaveBeenCalledWith('thread-1', 'p1', DEFAULT_PAYLOAD_PREVIEW_BYTES);
    expect(getBindingMock('GetPayloadChunk')).not.toHaveBeenCalled();
    expect((await findByTestId('lazy-content-preview')).textContent).toBe('PREVIEW BODY');
    expect(getByTestId('lazy-content-show-full').textContent).toContain('64.0 KB');

    await fireEvent.click(getByTestId('lazy-content-show-full'));

    expect(getBindingMock('GetPayloadChunk')).toHaveBeenCalledWith(
      'thread-1',
      'p1',
      'PREVIEW BODY'.length,
      DEFAULT_PAYLOAD_CHUNK_BYTES,
    );
    expect((await findByTestId('lazy-content-full')).textContent).toBe('PREVIEW BODYFULL BODY CONTENT');
  });

  it('discarding local state on collapse re-expands from the payload cache', async () => {
    setBindingMock('GetPayloadPreview', async () => ({
      data: 'PREVIEW',
      totalSize: 8 * 1024,
      isComplete: true,
    }));
    setBindingMock('GetPayloadChunk', async () => ({
      data: 'FULL',
      offset: 7,
      nextOffset: 4,
      totalSize: 4,
      isComplete: true,
    }));
    const preview = 'a'.repeat(MAX_INLINE_BYTES + 1);
    const { findByTestId, getByTestId, queryByTestId } = render(LazyContentBlock, {
      props: { threadId: 'thread-1', payloadId: 'p1', preview },
    });

    const toggle = getByTestId('lazy-content-toggle');
    await fireEvent.click(toggle);
    expect((await findByTestId('lazy-content-preview')).textContent).toBe('PREVIEW');

    await fireEvent.click(toggle);
    expect(queryByTestId('lazy-content-full')).toBeNull();
    expect(getByTestId('lazy-content-preview')).toBeInTheDocument();

    await fireEvent.click(toggle);
    expect((await findByTestId('lazy-content-preview')).textContent).toBe('PREVIEW');
    expect(getBindingMock('GetPayloadPreview')).toHaveBeenCalledTimes(1);
  });

  it('surfaces preview fetch errors inline without swallowing them', async () => {
    setBindingMock('GetPayloadPreview', async () => {
      throw new Error('preview boom');
    });
    const preview = 'a'.repeat(MAX_INLINE_BYTES + 1);
    const { findByTestId, getByTestId } = render(LazyContentBlock, {
      props: { threadId: 'thread-1', payloadId: 'p1', preview },
    });
    await fireEvent.click(getByTestId('lazy-content-toggle'));
    const errorNode = await findByTestId('lazy-content-error');
    expect(errorNode.textContent).toContain('preview boom');
    expect(errorNode.getAttribute('role')).toBe('alert');
  });
  it('expands complete inline detail without reading an unrelated payload and resets when the source changes', async () => {
    const fetch = setBindingMock('GetPayloadPreview', async () => { throw new Error('Wrong content source'); });
    const detail = 'a'.repeat(MAX_INLINE_BYTES + 100) + 'END OF DETAIL';
    const view = render(LazyContentBlock, { props: { payloadId: undefined, preview: detail, fullText: detail } });
    const toggle = view.getByTestId('lazy-content-toggle');
    expect(toggle.getAttribute('aria-controls')).toBeTruthy();
    await fireEvent.click(toggle);
    expect(view.getByTestId('lazy-content-full').textContent).toBe(detail);
    expect(fetch).not.toHaveBeenCalled();
    await view.rerender({ payloadId: undefined, preview: 'short', fullText: undefined });
    expect(view.queryByTestId('lazy-content-full')).toBeNull();
    expect(view.getByTestId('lazy-content-preview').textContent).toBe('short');
    await view.rerender({ payloadId: undefined, preview: detail, fullText: detail });
    expect(view.getByTestId('lazy-content-toggle')).toHaveAttribute('aria-expanded', 'false');
  });

  it('offers the complete inline source when the supplied preview is already short', async () => {
    const view = render(LazyContentBlock, { props: { preview: 'Brief preview', fullText: 'Complete detail that differs from the preview' } });
    await fireEvent.click(view.getByTestId('lazy-content-toggle'));
    expect(view.getByTestId('lazy-content-full').textContent).toBe('Complete detail that differs from the preview');
  });

  it('stays expanded while the inline source text changes', async () => {
    const view = render(LazyContentBlock, { props: { preview: 'Brief preview', fullText: 'First detail' } });
    await fireEvent.click(view.getByTestId('lazy-content-toggle'));
    await view.rerender({ preview: 'Brief preview', fullText: 'First detail, then more' });
    expect(view.getByTestId('lazy-content-full').textContent).toBe('First detail, then more');
  });

});
