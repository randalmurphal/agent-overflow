// Integration tests for the in-thread agent-mode selection. On chat threads
// ModelProviderMenu exposes Build/Plan selection and an Option A indicator.
// These tests mount App, select a thread, and exercise the switch path.

import { describe, expect, it, beforeAll, beforeEach, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import App from '../../App.svelte';
// Transform the lazy panels before the first click starts the DOM wait.
import '../../lib/components/composer/toolbar/composerPickerPanels';
import type { Thread } from '../../lib/types/models';
import { setBindingMock } from '../mocks/bindings-app';
import {
  flush,
  installAnimateShim,
  installAppDefaults,
  installComposerDefaults,
  installThreadViewDefaults,
  makeIntegrationThread,
  resetAppState,
  seedSidebarProject,
} from './_helpers';

beforeAll(installAnimateShim);

async function mountWithThread(thread: Thread) {
  installAppDefaults();
  setBindingMock('ListThreads', async () => [thread]);
  seedSidebarProject([thread]);
  installThreadViewDefaults();
  installComposerDefaults(thread.id);
  setBindingMock('ListChatBarFavorites', async () => []);

  const rendered = render(App);
  await flush();
  const rows = rendered.getAllByText(thread.title);
  await fireEvent.click(rows[0]);
  await flush(15);
  return { ...rendered, thread };
}

describe('App integration — agent-mode toggle', () => {
  beforeEach(() => {
    resetAppState();
  });

  it('toggles chat → plan via thread options and calls UpdateThreadMode', async () => {
    const thread = makeIntegrationThread({ title: 'Default Thread', mode: 'chat' });
    const update = setBindingMock('UpdateThreadMode', async (_id, mode) => ({
      ...thread,
      mode: mode as Thread['mode'],
    }));
    const { findByTestId, queryByTestId } = await mountWithThread(thread);
    expect(queryByTestId('composer-mode-indicator')).toBeNull();

    await fireEvent.click(await findByTestId('composer-model-menu-trigger'));
    await fireEvent.click(await findByTestId('composer-options-trigger'));
    await fireEvent.click(await findByTestId('composer-options-mode-row'));
    await fireEvent.click(await findByTestId('composer-options-mode-plan'));
    await waitFor(() => expect(update).toHaveBeenCalled());
    expect(update.mock.calls[0][0]).toBe(thread.id);
    expect(update.mock.calls[0][1]).toBe('plan');
    await waitFor(() => expect(queryByTestId('composer-mode-indicator')).not.toBeNull());
  });

  it('surfaces an error toast when UpdateThreadMode rejects', async () => {
    const thread = makeIntegrationThread({ title: 'Reject Thread', mode: 'chat' });
    setBindingMock('UpdateThreadMode', async () => {
      throw new Error('backend down');
    });
    const consoleErr = vi.spyOn(console, 'error').mockImplementation(() => {});
    const { findByTestId, queryByTestId } = await mountWithThread(thread);
    await fireEvent.click(await findByTestId('composer-model-menu-trigger'));
    await fireEvent.click(await findByTestId('composer-options-trigger'));
    await fireEvent.click(await findByTestId('composer-options-mode-row'));
    await fireEvent.click(await findByTestId('composer-options-mode-plan'));
    await flush(10);

    await waitFor(() =>
      expect(
        consoleErr.mock.calls.some((c) =>
          String(c[0] ?? '').includes('agent mode toggle: UpdateThreadMode failed'),
        ),
      ).toBe(true),
    );
    // The mode stays on build (no Plan indicator) since the backend rejected.
    expect(queryByTestId('composer-mode-indicator')).toBeNull();
    consoleErr.mockRestore();
  });
});
