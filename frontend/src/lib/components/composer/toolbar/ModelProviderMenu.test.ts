import { beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';

import ModelProviderMenu from './ModelProviderMenu.svelte';
import { loadSettingsFixture as loadSettings } from '../../../../test/helpers/settingsFixture';
import { loadSettings as loadComputerSettings } from '../../../stores/settings.svelte';
import type { Item, Thread } from '../../../types/models';
import {
  getBindingMock,
  setBindingMock,
} from '../../../../test/mocks/bindings-app';
import { makeSettings } from '../../../../test/helpers/settings';
import { modelCatalog } from '../../../../test/helpers/modelCatalog';
import {
  buildPane as buildRegisteredPane,
  makeItem as makeBaseItem,
  makeThread as makeBaseThread,
} from '../../../../test/helpers/chat';
import { setChatBarFavorite } from '../../../stores/chatBarFavorites.svelte';
import { applyProviderStatusesSnapshot } from '../../../stores/providerStatus.svelte';
import {
  isAnyComposerPickerOpen,
  toggleComposerPicker,
} from '../../../stores/composerPickerRegistry.svelte';
import { applyFastModeState } from '../../../stores/fastModeState.svelte';
import { invalidateProviderModels } from '../../../stores/providerModels.svelte';
import { getToasts } from '../../../stores/toast.svelte';
import { settingsAsV0019 } from '../../../../test/helpers/olderComputer';
import { resetStagedBackends, stageBackend } from '../../../../test/helpers/backends';
import { getPinnedBackend } from '../../../transport/backends';
import { HOME_BACKEND } from '../../../transport/backendKey';
import { noteThread } from '../../../transport/entityIndex';
import { setCarriedSessionScopes } from '../../../transport/scopes';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    workspacePath: '/tmp',
    projectPath: '/tmp',
    ...overrides,
  });
}

function makeItem(overrides: Partial<Item> = {}): Item {
  return makeBaseItem({
    turnIndex: 1,
    kind: 'user_text',
    role: 'user',
    ...overrides,
  });
}

async function buildPane(thread: Thread, items: Item[] = []) {
  return buildRegisteredPane(thread, items);
}

describe('<ModelProviderMenu>', () => {
  beforeEach(() => {
    setBindingMock('ListChatBarFavorites', async () => []);
  });

  it('renders the active Claude model as a provider-free display label', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-haiku-4-6' }));
    const { getByTestId } = render(ModelProviderMenu, { props: { pane } });
    const trigger = getByTestId('composer-model-menu-trigger');
    expect(trigger.textContent ?? '').toMatch(/\bHaiku 4\.6\b/);
    expect(trigger.textContent ?? '').not.toMatch(/claude-haiku-4-6/);
    expect(trigger.textContent ?? '').not.toMatch(/\bClaude\b/);
    expect(trigger.textContent ?? '').not.toMatch(/\bCodex\b/);
  });

  it('labels an unrecorded model as the provider default', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: '' }));
    const { getByTestId } = render(ModelProviderMenu, { props: { pane } });
    const trigger = getByTestId('composer-model-menu-trigger');
    expect(trigger.textContent).toContain('Provider default');
    expect(trigger.textContent).not.toContain('No model');
  });

  it('shows the effective fallback model and retries the requested model when reselected', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-fable-5' }));
    pane.setEffectiveModel('claude-opus-4-8');
    setBindingMock('GetModelsForProvider', async (provider: unknown) => {
      if (provider !== 'claude') return modelCatalog([], 'shipped');
      return modelCatalog([
        { slug: 'claude-fable-5', name: 'Fable 5', provider: 'claude', capabilities: [] },
        { slug: 'claude-opus-4-8', name: 'Opus 4.8', provider: 'claude', capabilities: [] },
      ]);
    });
    const reconnect = setBindingMock('ReconnectSession', async () => {});
    const update = setBindingMock('UpdateThreadModelSelection', async () => pane.thread);

    const { getByTestId, findByRole } = render(ModelProviderMenu, { props: { pane } });
    expect(getByTestId('composer-model-menu-trigger').textContent).toContain('Opus 4.8');

    await fireEvent.click(getByTestId('composer-model-menu-trigger'));
    await fireEvent.click(await findByRole('menuitem', { name: /^Claude$/ }));
    await fireEvent.click(await findByRole('menuitem', { name: /Fable 5/i }));

    await waitFor(() => expect(update).toHaveBeenCalledWith('thread-1', 'claude', 'claude-fable-5'));
    expect(reconnect).not.toHaveBeenCalled();
    // The server's model projection, not an optimistic local reset, confirms it.
    expect(pane.activeModel).toBe('claude-opus-4-8');
    pane.applyEffectiveModel('', 1);
    expect(pane.thread?.model).toBe('claude-fable-5');
    expect(pane.activeModel).toBe('claude-fable-5');
    expect(update).toHaveBeenCalledTimes(1);
  });

  // Per-picker provider brand glyph: Claude uses the Anthropic mark
  // painted in Anthropic's coral `#d97757`, Codex uses the OpenAI
  // rosette in the muted foreground. Both match t3-code's
  // providerIconClassName convention in
  // apps/web/src/components/chat/ProviderModelPicker.tsx.
  // Class tokens, not a substring: `text-provider-claude` is a prefix of
  // `text-provider-claude-tui`, so a substring match would accept the
  // terminal-green tint as the Anthropic coral. The OpenAI mark must NOT
  // carry the coral — it should read as one piece with the label's muted
  // foreground instead.
  it.each<{ name: string; thread: Partial<Thread>; mark: string; other: string; coral: boolean }>([
    { name: 'renders the Claude brand mark when provider is Claude', thread: { provider: 'claude' }, mark: 'lucide-claude', other: 'lucide-openai', coral: true },
    { name: 'renders the OpenAI brand mark when provider is Codex', thread: { provider: 'codex', model: 'gpt-5' }, mark: 'lucide-openai', other: 'lucide-claude', coral: false },
  ])('$name', async ({ thread, mark, other, coral }) => {
    const pane = await buildPane(makeFixtureThread(thread));
    const { getByTestId } = render(ModelProviderMenu, { props: { pane } });
    const trigger = getByTestId('composer-model-menu-trigger');
    expect(trigger.getAttribute('data-provider')).toBe(thread.provider);
    expect(trigger.querySelector(`.${other}`)).toBeNull();
    const svg = trigger.querySelector(`.${mark}`);
    expect(svg).not.toBeNull();
    expect((svg!.getAttribute('class') ?? '').split(/\s+/).includes('text-provider-claude')).toBe(coral);
  });

  it('warms the active provider cache on open', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude' }));
    const modelsMock = setBindingMock('GetModelsForProvider', async () => modelCatalog([
      { slug: 'claude-opus-4-5', name: 'Opus 4.5', provider: 'claude', capabilities: [] },
    ]));
    const { getByTestId } = render(ModelProviderMenu, { props: { pane } });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));
    await waitFor(() => {
      expect(modelsMock).toHaveBeenCalled();
    });
    expect(modelsMock.mock.calls.some((c) => c[0] === 'claude')).toBe(true);
  });

  it('renders DB-backed favorites above provider sections with normalized provider icons', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-opus-4-7' }));
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    setBindingMock('ListChatBarFavorites', async () => [
      {
        kind: 'model',
        provider: 'claude',
        value: 'claude-opus-4-7',
        label: 'Claude Opus 4.7',
        createdAt: 1,
      },
    ]);

    const { getByTestId, findByRole } = render(ModelProviderMenu, { props: { pane } });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    const favorite = await findByRole('menuitem', { name: /Opus 4.7/i });
    expect(favorite.querySelector('.lucide-claude')).not.toBeNull();
    expect(favorite.textContent ?? '').not.toMatch(/\bClaude\b/);
  });

  it('loads the favorites list once and updates EVERY mounted menu when it changes', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-opus-4-7' }));
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    const opus = {
      kind: 'model' as const,
      provider: 'claude',
      value: 'claude-opus-4-7',
      label: 'Claude Opus 4.7',
      createdAt: 1,
    };
    setBindingMock('SetChatBarFavorite', async () => [opus]);

    const first = render(ModelProviderMenu, { props: { pane } });
    render(ModelProviderMenu, { props: { pane } });
    const triggers = first.getAllByTestId('composer-model-menu-trigger');
    expect(triggers).toHaveLength(2);
    await fireEvent.click(triggers[0]);
    await fireEvent.click(triggers[1]);

    // One app-global list, one fetch — not one per mounted menu.
    await waitFor(() => {
      expect(getBindingMock('ListChatBarFavorites')!.mock.calls.length).toBe(1);
    });

    await setChatBarFavorite(opus, true);

    await waitFor(() => {
      expect(first.getAllByRole('menuitem', { name: /Opus 4\.7/i })).toHaveLength(2);
    });
  });

  it('shows a failed favorites load instead of an empty list', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-opus-4-7' }));
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    setBindingMock('ListChatBarFavorites', async () => {
      throw new Error('favorites unavailable');
    });

    const { getByTestId, findByTestId } = render(ModelProviderMenu, { props: { pane } });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    const errorRow = await findByTestId('chat-bar-favorites-error');
    expect(errorRow.textContent ?? '').toMatch(/favorites unavailable/i);
  });

  it('filters favorites whose model is hidden in settings (star survives for re-show)', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-sonnet-4-6' }));
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    setBindingMock('GetSettings', async () =>
      makeSettings({ claudeHiddenModels: ['claude-opus-4-7'] }));
    await loadSettings();
    setBindingMock('ListChatBarFavorites', async () => [
      { kind: 'model', provider: 'claude', value: 'claude-opus-4-7', label: 'Claude Opus 4.7', createdAt: 1 },
      { kind: 'model', provider: 'claude', value: 'claude-opus-4-8', label: 'Claude Opus 4.8', createdAt: 2 },
    ]);

    const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, { props: { pane } });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    await findByRole('menuitem', { name: /Opus 4\.8/i });
    expect(queryByRole('menuitem', { name: /Opus 4\.7/i })).toBeNull();

    // Re-showing the model in settings brings the star back — the
    // favorite row was filtered, never deleted.
    setBindingMock('GetSettings', async () => makeSettings({ claudeHiddenModels: [] }));
    await loadSettings();
    await findByRole('menuitem', { name: /Opus 4\.7/i });
  });

  it('claude-tui submenu shares the claude hide-list', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-sonnet-4-6' }));
    setBindingMock('GetSettings', async () =>
      makeSettings({ claudeTuiEnabled: true, claudeHiddenModels: ['claude-opus-4-7'] }));
    await loadSettings();
    setBindingMock('GetModelsForProvider', async () => modelCatalog([
      { slug: 'claude-opus-4-8', name: 'Claude Opus 4.8', provider: 'claude-tui', capabilities: [] },
      { slug: 'claude-opus-4-7', name: 'Claude Opus 4.7', provider: 'claude-tui', capabilities: [] },
    ]));

    const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, { props: { pane } });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));
    const tuiRow = await findByRole('menuitem', { name: /^Claude TUI$/ });
    await fireEvent.click(tuiRow);

    await findByRole('menuitem', { name: /Opus 4\.8/i });
    expect(queryByRole('menuitem', { name: /Opus 4\.7/i })).toBeNull();
  });

  it('drops hidden models from the provider submenu but keeps the active model row', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-opus-4-5' }));
    setBindingMock('GetSettings', async () =>
      makeSettings({ claudeHiddenModels: ['claude-opus-4-5', 'claude-opus-4-7'] }));
    await loadSettings();
    setBindingMock('GetModelsForProvider', async () => modelCatalog([
      { slug: 'claude-opus-4-8', name: 'Claude Opus 4.8', provider: 'claude', capabilities: [] },
      { slug: 'claude-opus-4-7', name: 'Claude Opus 4.7', provider: 'claude', capabilities: [] },
      { slug: 'claude-opus-4-5', name: 'Claude Opus 4.5', provider: 'claude', capabilities: [] },
    ]));

    const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, { props: { pane } });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));
    const claudeRow = await findByRole('menuitem', { name: /^Claude$/ });
    await fireEvent.click(claudeRow);

    await findByRole('menuitem', { name: /Opus 4\.8/i });
    // Active model stays listed even though it's hidden — the picker
    // must never show "nothing selected".
    await findByRole('menuitem', { name: /Opus 4\.5/i });
    // Hidden non-active model is gone.
    expect(queryByRole('menuitem', { name: /Opus 4\.7/i })).toBeNull();
  });

  it('renders provider model rows with the favorite star before the label', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-sonnet-4-6' }));
    setBindingMock('GetModelsForProvider', async () => modelCatalog([
      { slug: 'claude-opus-4-7', name: 'Claude Opus 4.7', provider: 'claude', capabilities: [] },
    ]));
    setBindingMock('ListChatBarFavorites', async () => [
      {
        kind: 'model',
        provider: 'claude',
        value: 'claude-opus-4-7',
        label: 'Claude Opus 4.7',
        createdAt: 1,
      },
    ]);

    const { getByTestId, findByRole } = render(ModelProviderMenu, { props: { pane } });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));
    // Anchored so it targets the "Claude" submenu, not "Claude TUI".
    const claudeRow = await findByRole('menuitem', { name: /^Claude$/ });
    await fireEvent.click(claudeRow);

    await waitFor(() => {
      expect(document.querySelector(
        '[role="menuitem"] button[aria-label="Remove Opus 4.7 from favorites"]',
      )).not.toBeNull();
    });
    const option = document.querySelector(
      '[role="menuitem"] button[aria-label="Remove Opus 4.7 from favorites"]',
    )!.closest('[role="menuitem"]')!;
    const star = option.querySelector('button[aria-label="Remove Opus 4.7 from favorites"]');
    expect(star).not.toBeNull();
    expect(option.textContent?.trim().startsWith('Opus 4.7')).toBe(true);
    expect(star!.compareDocumentPosition(option.querySelector('span.min-w-0')!)).toBe(
      Node.DOCUMENT_POSITION_FOLLOWING,
    );
  });

  // Regression: Escape inside a nested submenu must close ONLY the
  // submenu, not the whole stack. After the portal-to-body fix every
  // open Popover attaches its own document-level keydown handler, and
  // stopPropagation does NOT stop sibling listeners on the same
  // element — so both parent + child handlers used to fire at once and
  // collapse the entire stack on a single Escape. Fix: the parent
  // checks `hasOpenDescendantPopover` before handling and skips when
  // a deeper popover is live.
  it('Escape inside a submenu closes only the submenu (parent stays open)', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude' }));
    setBindingMock('GetModelsForProvider', async (provider: unknown) => {
      if (provider === 'codex') {
        return modelCatalog([{ slug: 'gpt-5.4', name: 'GPT 5.4', provider: 'codex', capabilities: [] }]);
      }
      return modelCatalog([], 'shipped');
    });

    const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, {
      props: { pane },
    });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    // Open the Codex submenu.
    const codexRow = await findByRole('menuitem', { name: /Codex/i });
    await fireEvent.click(codexRow);
    // Wait for the submenu's model row to mount.
    await findByRole('menuitem', { name: /GPT 5.4/i });

    // Parent menu + submenu are both open here. Before the fix, this
    // Escape press would collapse the whole stack.
    await fireEvent.keyDown(document, { key: 'Escape' });
    await Promise.resolve();

    // Submenu should be gone — no GPT 5.4 row anymore.
    expect(queryByRole('menuitem', { name: /GPT 5.4/i })).toBeNull();
    // Parent menu should still be mounted — the Codex row is still
    // reachable. If the fix regressed, this would also disappear.
    expect(queryByRole('menuitem', { name: /Codex/i })).not.toBeNull();
  });

  // Regression: real browsers fire `mousedown` BEFORE `click`. Popover
  // listens on document-level mousedown to detect outside clicks — so
  // when the user clicks a model in the nested submenu, mousedown
  // fires first and the parent popover's handler runs. After portal-
  // to-body both popovers are siblings under <body>, so the parent
  // can't see the child via DOM-contains; it used to treat the click
  // as "outside", close itself, unmount the submenu, and leave the
  // click event with nowhere to land. Fire the full mousedown+click
  // sequence here so the regression can't hide behind the single-
  // event shortcut fireEvent.click takes.
  it('selecting a submenu model works when mousedown precedes click (real browser sequence)', async () => {
    const pane = await buildPane(
      makeFixtureThread({ provider: 'claude', model: 'claude-sonnet-4-6' }),
    );
    setBindingMock('GetModelsForProvider', async (provider: unknown) => {
      if (provider === 'codex') {
        return modelCatalog([{ slug: 'gpt-5.4', name: 'GPT 5.4', provider: 'codex', capabilities: [] }]);
      }
      return modelCatalog([], 'shipped');
    });
    setBindingMock(
      'UpdateThreadModelSelection',
      async () => makeFixtureThread({ provider: 'codex', model: 'gpt-5.4' }),
    );

    const { getByTestId, findByRole } = render(ModelProviderMenu, { props: { pane } });

    const trigger = getByTestId('composer-model-menu-trigger');
    await fireEvent.mouseDown(trigger);
    await fireEvent.click(trigger);

    const codexRow = await findByRole('menuitem', { name: /Codex/i });
    await fireEvent.mouseDown(codexRow);
    await fireEvent.click(codexRow);

    const gptOption = await findByRole('menuitem', { name: /GPT 5.4/i });
    // Mousedown on the deep menu item is the critical step. If the
    // parent popover's outside-mousedown fires and closes prematurely,
    // the Menu's microtask-scheduled setFocus tears down, and the
    // later click never reaches onSelect.
    await fireEvent.mouseDown(gptOption);
    await fireEvent.click(gptOption);
    await Promise.resolve();
    await Promise.resolve();

    expect(getBindingMock('UpdateThreadModelSelection')!.mock.calls[0]).toEqual([
      'thread-1',
      'codex',
      'gpt-5.4',
    ]);
  });

  // Provider lock: once a thread has been used (any item persisted), the
  // thread has picked a lane. Locked chats expose only their own provider's
  // models, never the other provider. Unlocked (empty) threads still see all
  // three.
  it('on a locked chat, shows only the active provider — no other provider', async () => {
    const pane = await buildPane(
      makeFixtureThread({ provider: 'claude', model: 'claude-sonnet-4-6' }),
      [makeItem()],
    );
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));

    const { getByTestId, queryByRole, findByRole } = render(ModelProviderMenu, {
      props: { pane },
    });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    // Active provider's submenu stays reachable so in-provider model swaps
    // (sonnet ↔ opus) still work.
    await findByRole('menuitem', { name: /Claude/i });
    // The other provider is not offered.
    expect(queryByRole('menuitem', { name: /Codex/i })).toBeNull();
  });

  it('on a fresh (empty) thread, shows every enabled provider', async () => {
    const pane = await buildPane(
      makeFixtureThread({ provider: 'claude', model: 'claude-sonnet-4-6' }),
    );
    setBindingMock('GetSettings', async () => makeSettings({ claudeTuiEnabled: true }));
    await loadSettings();
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));

    const { getByTestId, findByRole } = render(ModelProviderMenu, {
      props: { pane },
    });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    // All three providers are offered on a fresh thread — Claude, the
    // interactive Claude TUI, and Codex. The Claude match is anchored so it
    // doesn't also pick up "Claude TUI".
    await findByRole('menuitem', { name: /^Claude$/ });
    await findByRole('menuitem', { name: 'Claude TUI' });
    await findByRole('menuitem', { name: /Codex/i });
  });

  // The claude-tui visibility toggle. Default-off, so the shipped default is
  // the interesting case: the picker must NOT offer the TUI until the user
  // turns it on in Settings → Claude Code → Setup.
  it('omits Claude TUI from a fresh thread while its toggle is off (the default)', async () => {
    const pane = await buildPane(
      makeFixtureThread({ provider: 'claude', model: 'claude-sonnet-4-6' }),
    );
    setBindingMock('GetSettings', async () => makeSettings());
    await loadSettings();
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));

    const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, {
      props: { pane },
    });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    // Wait for the menu to settle before asserting absence.
    await findByRole('menuitem', { name: /^Claude$/ });
    await findByRole('menuitem', { name: /Codex/i });
    expect(queryByRole('menuitem', { name: 'Claude TUI' })).toBeNull();
  });

  it('hides Claude TUI when Claude itself is off, whatever the TUI toggle says', async () => {
    const pane = await buildPane(
      makeFixtureThread({ provider: 'codex', model: 'gpt-5.4' }),
    );
    setBindingMock('GetSettings', async () =>
      makeSettings({ claudeEnabled: false, claudeTuiEnabled: true }));
    await loadSettings();
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));

    const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, {
      props: { pane },
    });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    await findByRole('menuitem', { name: /Codex/i });
    expect(queryByRole('menuitem', { name: 'Claude TUI' })).toBeNull();
    expect(queryByRole('menuitem', { name: /^Claude$/ })).toBeNull();
  });

  // The existing-thread guarantee: disabling a provider is a statement about
  // NEW work. A thread already running on claude-tui keeps its own submenu, so
  // in-provider model swaps still work — the same posture claudeEnabled=false
  // has always had for a claude thread.
  it('keeps a mounted claude-tui thread its own submenu while the toggle is off', async () => {
    const pane = await buildPane(
      makeFixtureThread({ provider: 'claude-tui', model: 'claude-sonnet-4-6' }),
    );
    setBindingMock('GetSettings', async () => makeSettings());
    await loadSettings();
    setBindingMock('GetModelsForProvider', async () => modelCatalog([
      { slug: 'claude-opus-4-8', name: 'Claude Opus 4.8', provider: 'claude-tui', capabilities: [] },
    ]));

    const { getByTestId, findByRole } = render(ModelProviderMenu, {
      props: { pane },
    });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    const tuiRow = await findByRole('menuitem', { name: 'Claude TUI' });
    await fireEvent.click(tuiRow);
    await findByRole('menuitem', { name: /Opus 4\.8/i });
  });

  it('filters a claude-tui favorite while the toggle is off, and restores it when enabled', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-sonnet-4-6' }));
    setBindingMock('GetSettings', async () => makeSettings());
    await loadSettings();
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    setBindingMock('ListChatBarFavorites', async () => [
      {
        kind: 'model',
        provider: 'claude-tui',
        value: 'claude-opus-4-8',
        label: 'Claude Opus 4.8',
        createdAt: 1,
      },
    ]);

    const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, {
      props: { pane },
    });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    await findByRole('menuitem', { name: /^Claude$/ });
    // A starred model must not be a back door onto a provider the picker is
    // not offering.
    expect(queryByRole('menuitem', { name: /Opus 4\.8/i })).toBeNull();

    setBindingMock('GetSettings', async () => makeSettings({ claudeTuiEnabled: true }));
    await loadSettings();
    await findByRole('menuitem', { name: /Opus 4\.8/i });
  });

  it('hides providers whose CLI binary is reported not_found (including dependent claude-tui), keeping the active provider', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'codex', model: 'gpt-5.4' }));
    setBindingMock('GetSettings', async () => makeSettings({ claudeTuiEnabled: true }));
    await loadSettings();
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
    applyProviderStatusesSnapshot([
      { provider: 'claude', status: 'not_found', message: 'missing' },
      { provider: 'codex', status: 'ready', version: '0.160.0' },
      { provider: 'agy', status: 'not_found', message: 'missing' },
    ]);

    const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, { props: { pane } });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    await findByRole('menuitem', { name: /Codex/i });
    expect(queryByRole('menuitem', { name: /^Claude$/ })).toBeNull();
    expect(queryByRole('menuitem', { name: 'Claude TUI' })).toBeNull();
    expect(queryByRole('menuitem', { name: /Antigravity/i })).toBeNull();
  });

  it('hides Antigravity on an older v0.0.19 computer that lacks agyEnabled', async () => {
    const pane = await buildPane(makeFixtureThread({ provider: 'claude', model: 'claude-sonnet-4-6' }));
    setBindingMock('GetSettings', async () => settingsAsV0019());
    await loadSettings();
    setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));

    const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, { props: { pane } });
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));

    await findByRole('menuitem', { name: /^Claude$/ });
    expect(queryByRole('menuitem', { name: /Antigravity/i })).toBeNull();
  });

  it('filters the provider submenu using the thread computer’s hidden models rather than home’s', async () => {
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
    try {
      await loadComputerSettings(HOME_BACKEND);
      await loadComputerSettings('nexus');

      const pane = await buildPane(makeFixtureThread({
        id: 'thread-remote',
        provider: 'claude',
        model: 'claude-sonnet-4-6',
      }));
      const { getByTestId, findByRole, queryByRole } = render(ModelProviderMenu, { props: { pane } });
      await fireEvent.click(getByTestId('composer-model-menu-trigger'));
      await fireEvent.click(await findByRole('menuitem', { name: /^Claude$/ }));

      // Nexus hides Opus 4.7 and keeps Opus 4.8 visible (opposite of home).
      await findByRole('menuitem', { name: /Opus 4\.8/i });
      expect(queryByRole('menuitem', { name: /Opus 4\.7/i })).toBeNull();
    } finally {
      resetStagedBackends();
    }
  });

  it('shows effort label on the trigger, context chip only when non-default, and monochrome Zap indicator when fast mode is on', async () => {
    setBindingMock('GetModelsForProvider', async () =>
      modelCatalog([
        {
          slug: 'claude-opus-4-7',
          name: 'Opus 4.7',
          provider: 'claude',
          capabilities: ['fast_mode'],
          reasoningEfforts: [
            { slug: 'low', label: 'Low' },
            { slug: 'medium', label: 'Medium' },
            { slug: 'high', label: 'High', default: true },
            { slug: 'max', label: 'Max' },
          ],
          contextWindows: [
            { tokens: 200_000, label: '200k', tier: 'standard' },
            { tokens: 1_000_000, label: '1M', tier: 'extended', default: true },
          ],
        },
      ]),
    );
    const pane = await buildPane(
      makeFixtureThread({
        provider: 'claude',
        model: 'claude-opus-4-7',
        reasoningEffort: 'high',
        contextWindow: 1_000_000,
        fastMode: false,
      }),
    );

    const { getByTestId, queryByTestId } = render(ModelProviderMenu, { props: { pane } });
    await waitFor(() => expect(getByTestId('composer-effort-label').textContent).toBe('High'));
    // Default 1M context stays quiet; fast indicator absent when off.
    expect(queryByTestId('composer-context-chip')).toBeNull();
    expect(queryByTestId('composer-fast-indicator')).toBeNull();

    // Non-default 200k context shows chip, and fast mode shows Lucide Zap icon (no emoji).
    pane.replaceThread(
      makeFixtureThread({
        provider: 'claude',
        model: 'claude-opus-4-7',
        reasoningEffort: 'high',
        contextWindow: 200_000,
        fastMode: true,
      }),
    );
    await waitFor(() => expect(getByTestId('composer-context-chip').textContent).toBe('200k'));
    const zapBtn = getByTestId('composer-fast-indicator');
    expect(zapBtn.querySelector('[data-meter-icon="zap"]')).not.toBeNull();
    expect(zapBtn.textContent?.trim()).toBe('');
  });

  it('opens on Effort via effort picker chord, reports open across all sections, and navigates effort/fast/context with hjkl', async () => {
    setBindingMock('GetModelsForProvider', async () =>
      modelCatalog([
        {
          slug: 'claude-opus-4-7',
          name: 'Opus 4.7',
          provider: 'claude',
          capabilities: ['fast_mode'],
          reasoningEfforts: [
            { slug: 'low', label: 'Low' },
            { slug: 'high', label: 'High', default: true },
            { slug: 'max', label: 'Max' },
          ],
          contextWindows: [
            { tokens: 200_000, label: '200k', tier: 'standard' },
            { tokens: 1_000_000, label: '1M', tier: 'extended', default: true },
          ],
        },
      ]),
    );
    const setEffort = setBindingMock('UpdateThreadReasoningEffort', async (_id: unknown, effort: unknown) =>
      makeFixtureThread({ provider: 'claude', model: 'claude-opus-4-7', reasoningEffort: effort as 'max' }),
    );
    const setFast = setBindingMock('UpdateThreadFastMode', async (_id: unknown, on: unknown) =>
      makeFixtureThread({
        provider: 'claude',
        model: 'claude-opus-4-7',
        reasoningEffort: 'max',
        contextWindow: 1_000_000,
        fastMode: Boolean(on),
      }),
    );
    const setCtx = setBindingMock('UpdateThreadContextWindow', async (_id: unknown, tokens: unknown) =>
      makeFixtureThread({ provider: 'claude', model: 'claude-opus-4-7', contextWindow: Number(tokens) }),
    );

    const pane = await buildPane(
      makeFixtureThread({
        provider: 'claude',
        model: 'claude-opus-4-7',
        reasoningEffort: 'high',
        contextWindow: 1_000_000,
        fastMode: false,
      }),
    );

    const { getByTestId, queryByTestId } = render(ModelProviderMenu, { props: { pane } });
    await waitFor(() => expect(getByTestId('composer-effort-label').textContent).toBe('High'));

    // Cmd+Shift+E opens focused on the current Effort pill (`high`) with highlighted section.
    expect(toggleComposerPicker(pane.paneId, 'effort')).toBe(true);
    expect(isAnyComposerPickerOpen()).toBe(true);
    const popover = await waitFor(() => getByTestId('composer-model-effort-popover'));
    await waitFor(() =>
      expect(document.activeElement).toBe(getByTestId('composer-effort-option-high')),
    );
    expect(getByTestId('composer-effort-section')).toHaveAttribute('data-effort-highlighted', 'true');

    // `l` moves right to `max`, Enter selects it.
    await fireEvent.keyDown(popover, { key: 'l' });
    expect(document.activeElement).toBe(getByTestId('composer-effort-option-max'));
    await fireEvent.keyDown(popover, { key: 'Enter' });
    await waitFor(() => expect(setEffort).toHaveBeenCalledWith('thread-1', 'max'));

    // Re-open on Effort, `j` moves to Fast mode: `l`/`h` do NOT toggle, Enter DOES.
    toggleComposerPicker(pane.paneId, 'effort');
    const popover2 = await waitFor(() => getByTestId('composer-model-effort-popover'));
    await waitFor(() => expect(document.activeElement).toBe(getByTestId('composer-effort-option-max')));
    await fireEvent.keyDown(popover2, { key: 'j' });
    expect(document.activeElement).toBe(getByTestId('composer-fast-toggle'));
    await fireEvent.keyDown(popover2, { key: 'l' });
    expect(setFast).not.toHaveBeenCalled();
    await fireEvent.keyDown(popover2, { key: 'Enter' });
    await waitFor(() => expect(setFast).toHaveBeenCalledWith('thread-1', true));

    // Clicking the Zap indicator opens on `fast` with the toggle switch on and reports
    // `isAnyComposerPickerOpen() === true`; a second real pointer sequence closes it
    // instead of outside-click dismissing and reopening on `click`.
    const zapBtn = await waitFor(() => getByTestId('composer-fast-indicator'));
    await fireEvent.pointerDown(zapBtn);
    await fireEvent.mouseDown(zapBtn);
    await fireEvent.click(zapBtn);
    await waitFor(() => expect(getByTestId('composer-model-effort-popover')).toBeInTheDocument());
    expect(getByTestId('composer-fast-toggle').querySelector('[data-fast-switch="on"]')).not.toBeNull();
    expect(isAnyComposerPickerOpen()).toBe(true);
    await fireEvent.pointerDown(zapBtn);
    await fireEvent.mouseDown(zapBtn);
    await fireEvent.click(zapBtn);
    await waitFor(() => expect(queryByTestId('composer-model-effort-popover')).toBeNull());
    expect(isAnyComposerPickerOpen()).toBe(false);

    // Re-open via Zap and verify `model` chord closes it in one press.
    await fireEvent.click(zapBtn);
    await waitFor(() => expect(getByTestId('composer-model-effort-popover')).toBeInTheDocument());
    toggleComposerPicker(pane.paneId, 'model');
    await waitFor(() => expect(queryByTestId('composer-model-effort-popover')).toBeNull());
    expect(isAnyComposerPickerOpen()).toBe(false);

    // Re-open on Effort, `j` → Fast, `j` → Context (`1M` active), `h` → `200k`, Enter applies.
    toggleComposerPicker(pane.paneId, 'effort');
    const popover3 = await waitFor(() => getByTestId('composer-model-effort-popover'));
    await waitFor(() => expect(document.activeElement).toBe(getByTestId('composer-effort-option-max')));
    await fireEvent.keyDown(popover3, { key: 'j' });
    await fireEvent.keyDown(popover3, { key: 'j' });
    expect(document.activeElement).toBe(getByTestId('composer-context-option-1000000'));
    await fireEvent.keyDown(popover3, { key: 'h' });
    expect(document.activeElement).toBe(getByTestId('composer-context-option-200000'));
    await fireEvent.keyDown(popover3, { key: 'Enter' });
    await waitFor(() => expect(setCtx).toHaveBeenCalledWith('thread-1', 200_000));
  });

  it('surfaces fast-mode contradiction states, silent eager preload failure, no-effort models, Codex Max/Ultra, and catalog refresh', async () => {
    // 1. Eager preload failure does not toast.
    setBindingMock('GetModelsForProvider', async () => {
      throw new Error('catalog offline');
    });
    const toastsBefore = getToasts().length;
    const pane = await buildPane(
      makeFixtureThread({
        id: 'thread-fast',
        provider: 'codex',
        model: 'gpt-5.6-sol',
        reasoningEffort: 'ultra',
        fastMode: true,
        contextWindow: 272_000,
      }),
    );
    const { getByTestId, queryByTestId } = render(ModelProviderMenu, { props: { pane } });
    await waitFor(() => expect(getBindingMock('GetModelsForProvider')).toHaveBeenCalled());
    expect(getToasts().length).toBe(toastsBefore);

    // 2. Fast-mode contradiction states: off -> cooldown -> confirmed on.
    applyFastModeState({ threadId: 'thread-fast', state: 'off', disabledReason: 'cooldown' });
    const zapBtn = getByTestId('composer-fast-indicator');
    await waitFor(() => expect(zapBtn).toHaveAttribute('data-contradicted', 'true'));
    expect(zapBtn.getAttribute('title')).toMatch(/cooldown/i);

    applyFastModeState({ threadId: 'thread-fast', state: 'on' });
    await waitFor(() => expect(zapBtn).not.toHaveAttribute('data-contradicted'));

    // 3. Codex Max/Ultra efforts and refreshed context options appear after catalog invalidation;
    //    fast OFF stays offered even when the model drops the `fast_mode` capability.
    setBindingMock('GetModelsForProvider', async () =>
      modelCatalog([
        {
          slug: 'gpt-5.6-sol',
          name: 'GPT 5.6 Sol',
          provider: 'codex',
          capabilities: [], // dropped fast_mode, but thread still has fastMode=true
          reasoningEfforts: [
            { slug: 'high', label: 'High' },
            { slug: 'max', label: 'Max' },
            { slug: 'ultra', label: 'Ultra' },
          ],
          contextWindows: [
            { tokens: 272_000, label: '272k', tier: 'standard', default: true },
            { tokens: 1_050_000, label: '1M', tier: 'extended' },
          ],
        },
        {
          slug: 'no-effort-model',
          name: 'No Effort',
          provider: 'codex',
          reasoningEfforts: [],
          contextWindows: [{ tokens: 128_000, label: '128k', tier: 'standard', default: true }],
        },
      ]),
    );
    invalidateProviderModels('codex');
    await fireEvent.click(getByTestId('composer-model-menu-trigger'));
    await waitFor(() => {
      expect(getByTestId('composer-effort-option-max')).toBeInTheDocument();
      expect(getByTestId('composer-effort-option-ultra')).toBeInTheDocument();
      expect(getByTestId('composer-fast-toggle')).toBeInTheDocument();
      expect(getByTestId('composer-context-option-1050000')).toBeInTheDocument();
    });

    // 4. Switching to a model with no effort tiers and fast off hides the effort/options footer.
    pane.replaceThread(
      makeFixtureThread({
        id: 'thread-fast',
        provider: 'codex',
        model: 'no-effort-model',
        fastMode: false,
        contextWindow: 128_000,
      }),
    );
    await waitFor(() => expect(queryByTestId('composer-effort-section')).toBeNull());
  });
});
