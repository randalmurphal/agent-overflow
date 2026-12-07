// createStore against a mounted Svelte component in Chromium: a reset paints
// the initial state through the signals the component already reads, and
// releases the listeners the store's lifetime holds.

import { render } from '@testing-library/svelte';
import { flushSync } from 'svelte';
import { SvelteMap } from 'svelte/reactivity';
import { describe, expect, it } from 'vitest';
import StoreCells from '../../test/fixtures/StoreCells.svelte';
import { trackLiveListeners } from '../../test/helpers/liveListeners';
import { testStore } from '../../test/helpers/testStore';

describe('createStore in Chromium', () => {
  it('repaints the initial state after a reset', () => {
    const store = testStore();
    const label = store.state(() => 'initial');
    const rows = store.collection(new SvelteMap<string, string>());
    const view = render(StoreCells, { props: { label, rows } });
    const text = (id: string) => view.getByTestId(id).textContent?.trim();

    label.current = 'changed';
    rows.set('a', 'row a');
    rows.set('b', 'row b');
    flushSync();
    expect(text('store-label')).toBe('changed');
    expect(view.getByTestId('store-rows').children).toHaveLength(2);

    store.reset();
    flushSync();
    expect(text('store-label')).toBe('initial');
    expect(view.getByTestId('store-rows').children).toHaveLength(0);

    // The component still reads the same signals after the reset.
    label.current = 'again';
    rows.set('c', 'row c');
    flushSync();
    expect(text('store-label')).toBe('again');
    expect(view.getByTestId('store-rows').textContent).toBe('row c');
  });

  it('detaches the listeners its lifetime holds', () => {
    const listeners = trackLiveListeners(window, document);
    try {
      const store = testStore();
      let resizes = 0;
      store.lifetime.listen(window, 'resize', () => {
        resizes += 1;
      });
      store.lifetime.listen(document, 'visibilitychange', () => {});
      window.dispatchEvent(new Event('resize'));
      expect(listeners.live()).toBe(2);
      store.reset();
      expect(listeners.live()).toBe(0);
      window.dispatchEvent(new Event('resize'));
      expect(resizes).toBe(1);
    } finally {
      listeners.restore();
    }
  });
});
