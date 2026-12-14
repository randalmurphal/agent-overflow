import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';

import ModelProviderMenu from './ModelProviderMenu.svelte';
import { createThreadPane } from '../../../stores/thread.svelte';
import { buildPane, makeThread } from '../../../../test/helpers/chat';
import { setBindingMock } from '../../../../test/mocks/bindings-app';
import { modelCatalog } from '../../../../test/helpers/modelCatalog';
import { ThreadMCPServer } from '../../../stores/bindings';
import {
  isAnyComposerPickerOpen,
  toggleComposerPicker,
} from '../../../stores/composerPickerRegistry.svelte';
import { noteThread } from '../../../transport/entityIndex';
import { setCarriedSessionScopes } from '../../../transport/scopes';
import { resetRunMode, setRunMode } from '../../../../test/runMode';
import { HOME_BACKEND } from '../../../transport/backendKey';
import { stageBackend, resetStagedBackends } from '../../../../test/helpers/backends';
import { getToasts } from '../../../stores/toast.svelte';
import { withEmptyDraftCleanup } from '../../../stores/emptyDraftCleanup';

function mcpRow(overrides: Partial<ThreadMCPServer> & { name: string }): ThreadMCPServer {
  return new ThreadMCPServer({
    provider: 'claude',
    status: 'not-started',
    disabled: false,
    source: 'config',
    ...overrides,
  });
}

describe('<ModelProviderMenu>', () => {
  beforeEach(() => {
    setBindingMock('ListChatBarFavorites', async () => []);
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    setBindingMock('ListThreadMcpServers', async () => []);
    setBindingMock('ListWorkspaceMcpServers', async () => []);
  });

  afterEach(() => {
    resetStagedBackends();
    resetRunMode();
    vi.restoreAllMocks();
  });

  it('shows options inside the model picker and only non-default status icons beside it', async () => {
    const pane = await buildPane(
      makeThread({ provider: 'claude', mode: 'chat', runtimeMode: 'full-access' }),
    );
    const { getByTestId, findByTestId, queryByTestId } = render(ModelProviderMenu, {
      props: { pane, showMode: true, showAccess: true, showMcp: true, hasCurrentPlan: false },
    });

    const trigger = getByTestId('composer-model-menu-trigger');
    expect(queryByTestId('composer-options-trigger')).toBeNull();
    await fireEvent.click(trigger);
    await fireEvent.click(getByTestId('composer-options-trigger'));
    expect(await findByTestId('composer-options-popover')).toBeInTheDocument();
    expect(queryByTestId('composer-model-effort-popover')).toBeNull();
    await fireEvent.click(getByTestId('composer-model-tab'));
    expect(await findByTestId('composer-model-effort-popover')).toBeInTheDocument();
    await fireEvent.click(trigger);
    expect(queryByTestId('composer-mode-indicator')).toBeNull();
    expect(queryByTestId('composer-access-indicator')).toBeNull();

    // Switching to Plan mode and Read-only surfaces inline status icons.
    pane.replaceThread(
      makeThread({ provider: 'claude', mode: 'plan', runtimeMode: 'read-only' }),
    );
    await waitFor(() => {
      expect(queryByTestId('composer-mode-indicator')).not.toBeNull();
      expect(queryByTestId('composer-access-indicator')).not.toBeNull();
    });
    expect(getByTestId('composer-mode-indicator').textContent?.trim()).toBe('');
    expect(getByTestId('composer-access-indicator')).toHaveAttribute('data-mode', 'read-only');

    // Clicking the access indicator opens the popover with Access already expanded.
    await fireEvent.click(getByTestId('composer-access-indicator'));
    expect(await findByTestId('composer-options-access-read-only')).toBeInTheDocument();
  });

  it('supports inline accordion expansion and full hjkl + arrow keyboard navigation', async () => {
    const updateMode = setBindingMock('UpdateThreadMode', async (_id: unknown, mode: unknown) =>
      makeThread({ provider: 'claude', mode: mode as 'chat' | 'plan', runtimeMode: 'full-access' }),
    );
    const pane = await buildPane(
      makeThread({ provider: 'claude', mode: 'chat', runtimeMode: 'full-access' }),
    );
    const { getByTestId, queryByTestId } = render(ModelProviderMenu, {
      props: { pane, showMode: true, showAccess: true, showMcp: true, hasCurrentPlan: false },
    });

    // Open via registry (`composer.picker.options` / Cmd+Shift+,)
    expect(toggleComposerPicker(pane.paneId, 'options')).toBe(true);
    const popover = await waitFor(() => getByTestId('composer-options-popover'));
    await waitFor(() => expect(document.activeElement).toBe(getByTestId('composer-options-mode-row')));

    // `l` expands Mode inline and focuses the active radio option; registry reports open.
    await fireEvent.keyDown(popover, { key: 'l' });
    await waitFor(() => expect(queryByTestId('composer-options-mode-plan')).not.toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(getByTestId('composer-options-mode-chat')));
    expect(isAnyComposerPickerOpen()).toBe(true);

    // Re-pressing `options` chord closes cleanly in one press from expanded Mode.
    toggleComposerPicker(pane.paneId, 'options');
    await waitFor(() => expect(queryByTestId('composer-options-popover')).toBeNull());
    expect(isAnyComposerPickerOpen()).toBe(false);

    // Re-open, expand Mode, `j` moves to Plan, `h` collapses back to the Mode header.
    toggleComposerPicker(pane.paneId, 'options');
    const popover2 = await waitFor(() => getByTestId('composer-options-popover'));
    await waitFor(() => expect(document.activeElement).toBe(getByTestId('composer-options-mode-row')));
    await fireEvent.keyDown(popover2, { key: 'l' });
    await waitFor(() => expect(queryByTestId('composer-options-mode-plan')).not.toBeNull());
    await fireEvent.keyDown(popover2, { key: 'j' });
    expect(document.activeElement).toBe(getByTestId('composer-options-mode-plan'));
    await fireEvent.keyDown(popover2, { key: 'h' });
    await waitFor(() => expect(queryByTestId('composer-options-mode-plan')).toBeNull());
    expect(document.activeElement).toBe(getByTestId('composer-options-mode-row'));

    // Expand again with ArrowRight, move down to Plan, and select with Enter.
    await fireEvent.keyDown(popover2, { key: 'ArrowRight' });
    await waitFor(() => expect(queryByTestId('composer-options-mode-plan')).not.toBeNull());
    await fireEvent.keyDown(popover2, { key: 'ArrowDown' });
    await fireEvent.keyDown(popover2, { key: 'Enter' });

    await waitFor(() => expect(updateMode).toHaveBeenCalledWith('thread-1', 'plan'));
    await waitFor(() => expect(queryByTestId('composer-options-popover')).toBeNull());
  });

  it('orders Access tiers most- to least-restrictive, enforces supportsAutoMode, and opens via access chord', async () => {
    setBindingMock('ListChatBarFavorites', async () => []);
    setBindingMock('GetModelsForProvider', async () =>
      modelCatalog([
        {
          slug: 'claude-haiku-4-5',
          name: 'Haiku 4.5',
          provider: 'claude',
          supportsAutoMode: false,
        },
      ]),
    );
    const updateAccess = setBindingMock('UpdateThreadRuntimeMode', async (_id: unknown, mode: unknown) =>
      makeThread({ provider: 'claude', model: 'claude-haiku-4-5', runtimeMode: mode as 'read-only' }),
    );
    const pane = await buildPane(
      makeThread({ provider: 'claude', model: 'claude-haiku-4-5', runtimeMode: 'full-access' }),
    );
    const { getByTestId, findByTestId } = render(ModelProviderMenu, {
      props: { pane, showMode: true, showAccess: true, showMcp: false, hasCurrentPlan: false },
    });

    // `composer.picker.access` opens with Access expanded.
    expect(toggleComposerPicker(pane.paneId, 'access')).toBe(true);
    const autoBtn = await findByTestId('composer-options-access-auto');
    await waitFor(() => expect(autoBtn).toBeDisabled());

    const body = autoBtn.closest('[data-options-body="access"]')!;
    const modes = Array.from(body.querySelectorAll('[role="menuitemradio"]')).map((el) =>
      el.getAttribute('data-testid')?.replace('composer-options-access-', ''),
    );
    expect(modes).toEqual(['read-only', 'approval-required', 'auto-accept-edits', 'auto', 'full-access']);

    // Selecting the already-active tier is a no-op and does not persist.
    await fireEvent.click(getByTestId('composer-options-access-full-access'));
    expect(updateAccess).not.toHaveBeenCalled();

    toggleComposerPicker(pane.paneId, 'access');
    await fireEvent.click(await findByTestId('composer-options-access-read-only'));
    await waitFor(() => expect(updateAccess).toHaveBeenCalledWith('thread-1', 'read-only'));
  });

  it('persists access mode to UpdateNewThreadDefaults on a draft placeholder without creating a thread', async () => {
    const updateDefaults = setBindingMock('UpdateNewThreadDefaults', async () => ({}));
    const updateThread = setBindingMock('UpdateThreadRuntimeMode', async () => makeThread());
    const pane = createThreadPane();
    pane.startDraftPlaceholder(
      { id: 'proj-1', name: 'proj', path: '/tmp', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false },
      'chat',
    );
    pane.applyDraftPlaceholderDefaults({ provider: 'claude', runtimeMode: 'full-access' });

    const { findByTestId } = render(ModelProviderMenu, {
      props: { pane, showMode: false, showAccess: true, showMcp: false, hasCurrentPlan: false },
    });
    toggleComposerPicker(pane.paneId, 'access');
    await fireEvent.click(await findByTestId('composer-options-access-read-only'));
    await waitFor(() => expect(updateDefaults).toHaveBeenCalled());
    expect(updateThread).not.toHaveBeenCalled();
  });

  it('applies access mode picked during an empty-draft delete to the placeholder it leaves', async () => {
    let releaseDelete!: () => void;
    const pendingDelete = new Promise<void>((resolve) => {
      releaseDelete = resolve;
    });
    const updateDefaults = setBindingMock('UpdateNewThreadDefaults', async () => ({}));
    const updateThread = setBindingMock('UpdateThreadRuntimeMode', async () =>
      makeThread({ runtimeMode: 'read-only' }),
    );

    const pane = await buildPane(
      makeThread({
        id: 'draft-1',
        provider: 'claude',
        runtimeMode: 'full-access',
        isDraft: true,
        projectId: 'project-1',
      }),
    );
    const cleanupPromise = withEmptyDraftCleanup(
      'draft-1',
      async () => {
        await pendingDelete;
        return true;
      },
      async () => {
        pane.dematerializeEmptyDraftThread();
      },
    );

    const { findByTestId } = render(ModelProviderMenu, {
      props: { pane, showMode: false, showAccess: true, showMcp: false, hasCurrentPlan: false },
    });
    toggleComposerPicker(pane.paneId, 'access');
    const clickPromise = fireEvent.click(await findByTestId('composer-options-access-read-only'));

    releaseDelete();
    await Promise.all([clickPromise, cleanupPromise]);

    await waitFor(() => expect(updateDefaults).toHaveBeenCalled());
    expect(updateThread).not.toHaveBeenCalled();
  });

  it('primes MCP count without status check, re-lists on expand, and guards remote MCP OAuth redirects', async () => {
    setRunMode('client');
    const windowOpen = vi.spyOn(window, 'open').mockReturnValue(null);
    const list = setBindingMock('ListThreadMcpServers', async () => [
      mcpRow({ name: 'atlassian', status: 'needs-auth', authStatus: 'oAuth', source: 'session' }),
      mcpRow({ name: 'disabled-srv', disabled: true }),
    ]);
    const auth = setBindingMock('TriggerMcpAuth', async () => ({
      authUrl: 'https://example.test/oauth',
      provider: 'claude',
      requiresUserAction: true,
    }));
    const openURL = setBindingMock('OpenExternalURL', async () => {});

    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));
    const { getByTestId, findByRole } = render(ModelProviderMenu, {
      props: { pane, showMode: true, showAccess: true, showMcp: true, hasCurrentPlan: false },
    });

    await waitFor(() => expect(list).toHaveBeenCalledTimes(1));
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));
    await fireEvent.click(getByTestId('composer-options-trigger'));
    expect(getByTestId('composer-mcp-count').textContent).toBe('1 on');

    // Expanding MCP triggers a fresh listing and renders the server rows inline.
    await fireEvent.click(getByTestId('composer-options-mcp-row'));
    const signInBtn = await findByRole('button', { name: 'Sign in to atlassian' });
    await waitFor(() => expect(signInBtn).not.toBeDisabled());
    await fireEvent.click(signInBtn);

    await waitFor(() => expect(auth).toHaveBeenCalledWith('thread-1', 'atlassian'));
    await waitFor(() =>
      expect(
        getToasts().some((t) =>
          t.message.includes('Sign in to atlassian from the computer running this workspace'),
        ),
      ).toBe(true),
    );
    expect(windowOpen).not.toHaveBeenCalled();
    expect(openURL).not.toHaveBeenCalled();
  });

  it('says a posts session keeps its thread tools on until it restarts', async () => {
    setBindingMock('ListThreadMcpServers', async () => [
      mcpRow({
        name: 'ao-thread-tools', status: 'disabled', untilRestart: true,
        toggleDisabledReason: 'Thread tools are disabled in Settings. This session can still post until it restarts.',
      }),
      mcpRow({ name: 'blocked-srv', status: 'disabled', toggleDisabledReason: 'Thread tools are disabled in Settings.' }),
    ]);
    const pane = await buildPane(makeThread({ id: 'thread-1', provider: 'claude' }));
    const { getByTestId, findByRole } = render(ModelProviderMenu, {
      props: { pane, showMode: true, showAccess: true, showMcp: true, hasCurrentPlan: false },
    });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));
    await fireEvent.click(getByTestId('composer-options-trigger'));
    await fireEvent.click(getByTestId('composer-options-mcp-row'));

    const kept = await findByRole('menuitem', { name: /ao-thread-tools/ });
    expect(kept.textContent).toContain('On until restart');
    expect(kept.textContent).not.toContain('Blocked');
    expect(kept.getAttribute('title')).toBe('Thread tools are disabled in Settings. This session can still post until it restarts.');
    expect(kept.getAttribute('aria-disabled')).toBe('true');
    expect(kept.querySelector('[data-mcp-status]')?.getAttribute('data-mcp-status')).toBe('until-restart');

    const blocked = await findByRole('menuitem', { name: /blocked-srv/ });
    expect(blocked.textContent).toContain('Blocked');
  });

  it('uses initiating backend when pane switches while TriggerMcpAuth is pending', async () => {
    setRunMode('local');
    stageBackend({ id: 'laptop' });
    setCarriedSessionScopes('laptop', ['settings:write']);
    noteThread('thread-remote', 'laptop');
    noteThread('thread-home', HOME_BACKEND);

    const windowOpen = vi.spyOn(window, 'open').mockReturnValue(null);
    const list = setBindingMock('ListThreadMcpServers', async () => [
      mcpRow({ name: 'atlassian', status: 'needs-auth', authStatus: 'oAuth', source: 'session' }),
    ]);
    let resolveAuth!: (res: { authUrl: string; provider: string; requiresUserAction: boolean }) => void;
    const auth = setBindingMock(
      'TriggerMcpAuth',
      async () =>
        new Promise<{ authUrl: string; provider: string; requiresUserAction: boolean }>((resolve) => {
          resolveAuth = resolve;
        }),
    );
    const openURL = setBindingMock('OpenExternalURL', async () => {});

    const pane = await buildPane(
      makeThread({ id: 'thread-remote', provider: 'claude', workspacePath: '/remote-repo' }),
    );
    const { getByTestId, findByTestId, findByRole } = render(ModelProviderMenu, {
      props: { pane, showMode: false, showAccess: false, showMcp: true, hasCurrentPlan: false },
    });

    await fireEvent.click(getByTestId('composer-model-menu-trigger'));
    await fireEvent.click(getByTestId('composer-options-trigger'));
    await fireEvent.click(await findByTestId('composer-options-mcp-row'));
    const signInBtn = await findByRole('button', { name: 'Sign in to atlassian' });
    await waitFor(() => expect(signInBtn).not.toBeDisabled());
    await fireEvent.click(signInBtn);
    await waitFor(() => expect(auth).toHaveBeenCalledWith('thread-remote', 'atlassian'));

    pane.replaceThread(makeThread({ id: 'thread-home', provider: 'claude', workspacePath: '/home-repo' }));
    await waitFor(() => expect(list.mock.calls.some((c) => c[0] === 'thread-home')).toBe(true));

    resolveAuth({ authUrl: 'https://example.test/oauth', provider: 'claude', requiresUserAction: true });
    await waitFor(() =>
      expect(
        getToasts().some((t) =>
          t.message.includes('Sign in to atlassian from the computer running this workspace'),
        ),
      ).toBe(true),
    );
    expect(windowOpen).not.toHaveBeenCalled();
    expect(openURL).not.toHaveBeenCalled();
  });

  it('surfaces MCP listing failures, signs in from a draft placeholder without materializing, and avoids re-listing within one workspace', async () => {
    setRunMode('client');
    const createThread = setBindingMock('CreateThread', async () => makeThread());
    const wsList = setBindingMock('ListWorkspaceMcpServers', async () => [
      mcpRow({ name: 'linear', status: 'needs-auth', authStatus: 'oAuth', source: 'config' }),
    ]);
    // Cached-grant sign-in returns empty authUrl: remote client must report already complete.
    const wsAuth = setBindingMock('TriggerWorkspaceMcpAuth', async () => ({
      authUrl: '',
      provider: 'claude',
      requiresUserAction: false,
    }));

    const placeholder = createThreadPane();
    placeholder.startDraftPlaceholder(
      { id: 'proj-1', name: 'proj', path: '/ws-one', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false },
      'chat',
    );
    placeholder.applyDraftPlaceholderDefaults({ provider: 'claude', runtimeMode: 'full-access' });

    const first = render(ModelProviderMenu, {
      props: { pane: placeholder, showMode: false, showAccess: false, showMcp: true, hasCurrentPlan: false },
    });
    await fireEvent.click(first.getByTestId('composer-model-menu-trigger'));
    await fireEvent.click(first.getByTestId('composer-options-trigger'));
    await fireEvent.click(await first.findByTestId('composer-options-mcp-row'));
    const signInBtn = await first.findByRole('button', { name: 'Sign in to linear' });
    await waitFor(() => expect(signInBtn).not.toBeDisabled());
    await fireEvent.click(signInBtn);
    await waitFor(() => expect(wsAuth).toHaveBeenCalledWith('claude', '/ws-one', 'linear'));
    expect(createThread).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(getToasts().some((t) => t.message.includes('Sign-in already complete for linear'))).toBe(true),
    );
    first.unmount();

    // Failed listing shows error state; switching threads inside one workspace does not re-list workspace cache.
    const listErr = setBindingMock('ListThreadMcpServers', async () => {
      throw new Error('mcp daemon unreachable');
    });
    const pane = await buildPane(makeThread({ id: 't-a', provider: 'claude', workspacePath: '/ws-shared' }));
    const second = render(ModelProviderMenu, {
      props: { pane, showMode: false, showAccess: false, showMcp: true, hasCurrentPlan: false },
    });
    await fireEvent.click(second.getByTestId('composer-model-menu-trigger'));
    await fireEvent.click(second.getByTestId('composer-options-trigger'));
    await fireEvent.click(await second.findByTestId('composer-options-mcp-row'));
    const errEl = await second.findByTestId('mcp-menu-error');
    expect(errEl.textContent).toContain('mcp daemon unreachable');
    expect(listErr).toHaveBeenCalled();
    expect(wsList).toHaveBeenCalled();
  });
});
