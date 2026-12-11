import { beforeEach, describe, expect, it, vi } from 'vitest';
import { runInterceptedCommand } from './composerCommandActions';
import { openSideChat } from '../../stores/sideChat';
import { createThreadPane, type ThreadPane } from '../../stores/thread.svelte';
import { ensureProviderModels } from '../../stores/providerModels.svelte';
import { loadSettings } from '../../stores/settings.svelte';
import { getPinnedBackend } from '../../transport/backends';
import { HOME_BACKEND } from '../../transport/backendKey';
import { noteThread } from '../../transport/entityIndex';
import { setCarriedSessionScopes } from '../../transport/scopes';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { makeThread } from '../../../test/helpers/chat';
import { modelCatalog } from '../../../test/helpers/modelCatalog';
import { makeSettings } from '../../../test/helpers/settings';
import { setBindingMock } from '../../../test/mocks/bindings-app';

// The action layer is tested through the seam each command routes into.
// `/side-chat` routes into the side chat store, which owns the fork, the
// companion and the fork's lifetime; here the contract is only that the
// dispatch reaches it and that its failure text is what the composer prints.
vi.mock('../../stores/sideChat', () => ({
  SIDE_CHAT_COMPANION_KIND: 'side-chat',
  openSideChat: vi.fn(async () => ({ error: '' })),
}));

function paneWithThread(): ThreadPane {
  const pane = createThreadPane({ paneId: 'main' });
  pane.replaceThread(makeThread({ id: 'thread-1' }));
  return pane;
}

beforeEach(() => {
  vi.mocked(openSideChat).mockClear();
  vi.mocked(openSideChat).mockResolvedValue({ error: '' });
});

describe('runInterceptedCommand /side-chat', () => {
  it('forks the pane it was typed in and reports success', async () => {
    const pane = paneWithThread();

    const result = await runInterceptedCommand(pane, { name: 'side-chat', arg: '' });

    expect(result).toEqual({ error: '' });
    expect(vi.mocked(openSideChat).mock.calls).toEqual([[pane]]);
  });

  it('prints the store’s failure next to the composer', async () => {
    vi.mocked(openSideChat).mockResolvedValue({ error: 'This pane already has a side chat open.' });

    const result = await runInterceptedCommand(paneWithThread(), { name: 'side-chat', arg: '' });

    expect(result).toEqual({ error: 'This pane already has a side chat open.' });
  });
});

describe('runInterceptedCommand /model', () => {
  it('resolves hidden models from the thread computer rather than home', async () => {
    stageBackend({ id: 'nexus', backendId: 'nexus-id' });
    setCarriedSessionScopes('nexus', ['threads:operate', 'settings:read']);
    noteThread('thread-remote', 'nexus');
    setBindingMock('GetSettings', async () => {
      if (getPinnedBackend() === 'nexus') {
        return makeSettings({ claudeHiddenModels: ['claude-opus-4-7'] });
      }
      return makeSettings({ claudeHiddenModels: ['claude-opus-4-8'] });
    });
    setBindingMock('GetModelsForProvider', async () => modelCatalog([
      { slug: 'claude-opus-4-8', name: 'Claude Opus 4.8', provider: 'claude', capabilities: [] },
      { slug: 'claude-opus-4-7', name: 'Claude Opus 4.7', provider: 'claude', capabilities: [] },
      { slug: 'claude-sonnet-4-6', name: 'Claude Sonnet 4.6', provider: 'claude', capabilities: [] },
    ]));
    const updated = setBindingMock('UpdateThreadModelSelection', async () => makeThread({
      id: 'thread-remote',
      provider: 'claude',
      model: 'claude-opus-4-8',
    }));
    try {
      await loadSettings(HOME_BACKEND);
      await loadSettings('nexus');
      await ensureProviderModels('claude', 'nexus');

      const pane = createThreadPane({ paneId: 'main' });
      pane.replaceThread(makeThread({ id: 'thread-remote', provider: 'claude', model: 'claude-sonnet-4-6' }));

      // Opus 4.7 is hidden on nexus, so `/model opus 4.7` must not resolve it.
      const hidden = await runInterceptedCommand(pane, { name: 'model', arg: 'claude-opus-4-7' });
      expect(hidden.error).not.toBe('');

      // Opus 4.8 is hidden on home, NOT on nexus, so `/model claude-opus-4-8` succeeds on nexus.
      const visible = await runInterceptedCommand(pane, { name: 'model', arg: 'claude-opus-4-8' });
      expect(visible).toEqual({ error: '' });
      expect(updated).toHaveBeenCalledWith('thread-remote', 'claude', 'claude-opus-4-8');
    } finally {
      resetStagedBackends();
    }
  });
});
