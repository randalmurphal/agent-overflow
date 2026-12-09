// The focus an open gives the bar's input is focus in the bar: a surface
// beneath it (the terminal) reads `isPaneFindBarFocused` to leave its keys
// and pastes to the bar.
import { afterEach, beforeEach, expect, it } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import PaneFindBar from './PaneFindBar.svelte';
import { closePaneFind, isPaneFindBarFocused, openPaneFind, registerPaneFindProvider } from '../../stores/paneFind.svelte';
import { setMainPaneLayoutForTest, setPaneLayoutItemsForTest } from '../../stores/paneLayout.svelte';
import { fakeFindProvider } from '../../../test/helpers/paneFind.svelte';

beforeEach(() => {
  setPaneLayoutItemsForTest([{ id: 'a', paneId: 'a', kind: 'thread', widthPx: 600 }]);
  registerPaneFindProvider('a', fakeFindProvider());
});

afterEach(() => {
  setMainPaneLayoutForTest();
  document.body.replaceChildren();
});

it('reports the bar focused when an open focuses its input, and unfocused when it closes', async () => {
  const { getByTestId } = render(PaneFindBar, { paneId: 'a', title: 'My thread', fallbackFocus: () => null });
  openPaneFind('a', { returnFocus: null });
  await tick();
  const input = getByTestId('pane-find-input');
  await waitFor(() => expect(document.activeElement).toBe(input));
  expect(isPaneFindBarFocused('a')).toBe(true);

  closePaneFind('a');
  await tick();
  expect(isPaneFindBarFocused('a')).toBe(false);
});
