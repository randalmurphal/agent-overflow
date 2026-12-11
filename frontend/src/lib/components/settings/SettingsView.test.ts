import { describe, expect, it, beforeEach, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import SettingsView from './SettingsView.svelte';
// SettingsView imports each page lazily (pageLoaders.ts). Loaded with the
// file through the static page map, a tab's case waits for the mount rather
// than for a first import transforming the page's component graph, which is
// load-dependent.
import './pages';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { resetKeybindingsStore } from '../../stores/keybindings.svelte';
import { getBindingMock, setBindingMock } from '../../../test/mocks/bindings-app';
import type { Settings } from '../../types/settings';
import { makeSettings } from '../../../test/helpers/settings';
import { modelCatalog } from '../../../test/helpers/modelCatalog';
import {
  settingsSectionGroups,
  settingsSectionIds,
  SETTINGS_SECTIONS,
} from '../../stores/settingsSections';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';
import { REMOTE_BACKEND_UUID, stageBackend } from '../../../test/helpers/backends';
import { grantBackendScopes } from '../../../test/helpers/scopes';
import { SCOPES } from '../../transport/scopes';
import { listenProviderUpdates } from '../../../test/helpers/providerUpdates';
import { getSettingsSection, openSettingsOverlay, setSettingsComputer } from '../../stores/settingsOverlay.svelte';
import { setSelectedBackend } from '../../stores/selectedBackend.svelte';
import { HOME_BACKEND } from '../../transport/backendKey';
import { applySettingsSnapshot, loadSettings as loadComputerSettings } from '../../stores/settings.svelte';

const BASE_SETTINGS: Settings = makeSettings();

async function seed(): Promise<void> {
  setBindingMock('GetSettings', async () => BASE_SETTINGS);
  setBindingMock('UpdateSettings', async () => BASE_SETTINGS);
  setBindingMock('Version', async () => '0.0.1');
  setBindingMock('GetProviderStatuses', async () => []);
  setBindingMock('CheckProviderUpdates', async () => []);
  setBindingMock('GetModelsForProvider', async () => modelCatalog([], 'shipped'));
  setBindingMock('ListProviderAccounts', async () => []);
  setBindingMock('GetKeybindings', async () => ({ bindings: [] }));
  setBindingMock('ListThreads', async () => []);
  setBindingMock('ListArchivedThreads', async () => []);
  // The storage page reads Claude Code's own transcript retention on mount.
  setBindingMock('GetClaudeTranscriptRetention', async () => ({
    settingsPath: '/home/test/.claude/settings.json',
    claudeDays: 30,
    explicit: false,
    sessionDays: 0,
  }));
  // The Performance page asks whether it runs under the Windows launcher.
  setBindingMock('IsWSL', async () => false);
  // The notifications block below reads the push status on mount.
  setBindingMock('GetPushSenderStatus', async () => ({
    configured: false,
    projectId: '',
    clientEmail: '',
    lastError: '',
    registeredDevices: 0,
  }));
  setBindingMock('GetThemeFiles', async () => ({
    dir: '/tmp/themes',
    themes: [],
    appearance: { mode: 'system', uiTheme: 'default', codeTheme: 'github' },
  }));
  setBindingMock('DiscoverComputers', async () => []);
  setBindingMock('ListAgentComputers', async () => []);
  setBindingMock('GetDeviceName', async () => ({ name: 'Mac', editable: true }));
  resetKeybindingsStore();
  await loadSettings();
}

describe('settings section map', () => {
  it('groups offered pages under nav clusters in render order, omitting Issues while off', () => {
    expect(settingsSectionGroups().map((g) => g.label)).toEqual([
      'Appearance',
      'App',
      'Devices',
      'Agents',
      'Workspace',
      'Data',
    ]);
    expect(settingsSectionGroups().map((g) => g.sections.map((s) => s.id))).toEqual([
      ['theme', 'typography', 'chat', 'sidebar', 'working-indicator'],
      ['threads', 'performance', 'keybindings', 'notifications', 'voice', 'updates', 'experimental'],
      ['systems', 'remote'],
      ['claude', 'codex', 'agy', 'commit-messages', 'browser', 'thread-tools', 'agent-profiles', 'agent-guide', 'memory'],
      ['projects', 'git', 'editor'],
      ['observability', 'storage'],
    ]);
  });

  it('includes the Issues group when issueTrackersEnabled is turned on', () => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
    expect(settingsSectionGroups().map((g) => g.label)).toEqual([
      'Appearance',
      'App',
      'Devices',
      'Agents',
      'Workspace',
      'Issues',
      'Data',
    ]);
    expect(settingsSectionGroups().find((g) => g.label === 'Issues')?.sections.map((s) => s.id)).toEqual([
      'tracker-connections', 'tracker-boards', 'tracker-statuses', 'tracker-fields',
      'tracker-start-work', 'tracker-points', 'tracker-time', 'tracker-agents',
    ]);
    expect(settingsSectionIds()).toHaveLength(SETTINGS_SECTIONS.length);
  });

  it('derives the keyboard-nav order from the same grouped list', () => {
    const ids = settingsSectionIds();
    expect(ids).toEqual(settingsSectionGroups().flatMap((g) => g.sections.map((s) => s.id)));
    expect(new Set(ids).size).toBe(ids.length);
  });

  it('gives every page a one-line description for the page header', () => {
    for (const section of SETTINGS_SECTIONS) {
      expect(section.description.length, section.id).toBeGreaterThan(0);
    }
  });
});

describe('<SettingsView> tabs', () => {
  beforeEach(async () => {
    await seed();
  });

  it('renders every page as a tab plus a decorative group label', async () => {
    const { getAllByRole, getAllByText } = render(SettingsView, { onClose: vi.fn() });
    expect(getAllByRole('tab')).toHaveLength(settingsSectionIds().length);
    for (const group of settingsSectionGroups()) {
      // A page may share its group's label's words (Issues > Agents and
      // the Agents group): the label is the one that is not a tab.
      const labels = getAllByText(group.label).filter((el) => el.getAttribute('role') !== 'tab' && !el.closest('[role="tab"]'));
      expect(labels, group.label).toHaveLength(1);
      expect(labels[0].getAttribute('aria-hidden')).toBe('true');
    }
  });

  it('renders the active page title and description above the page', async () => {
    const { getByTestId, getByRole } = render(SettingsView, { onClose: vi.fn() });
    const header = getByTestId('settings-page-header');
    expect(header).toHaveTextContent('Theme');
    expect(header).toHaveTextContent('Light or dark mode');

    await fireEvent.click(getByRole('tab', { name: 'Git' }));
    expect(getByTestId('settings-page-header')).toHaveTextContent('Git');
  });

  it('names the computer the Voice page configures', async () => {
    // The page reads the key file and voices: no key file written yet.
    setBindingMock('OpenAIKeyFile', async () => ({ path: '/data/credentials/openai-api-key', state: 'missing' }));
    setBindingMock('ReadAloudSource', async () => ({ available: false, voices: [] }));
    const { getByTestId, getByRole } = render(SettingsView, { onClose: vi.fn() });
    await fireEvent.click(getByRole('tab', { name: 'Voice' }));
    const header = getByTestId('settings-page-header');
    expect(header).toHaveTextContent('Computer:');
    expect(header).not.toHaveTextContent('Saved on this device.');
  });

  it('switches to the Observability page when clicked', async () => {
    // The page reads whether tracing is on, and was at launch: off.
    setBindingMock('GetObservabilityTracing', async () => ({ value: false, launched: false }));
    const { getByRole, findByLabelText } = render(SettingsView, { onClose: vi.fn() });
    await fireEvent.click(getByRole('tab', { name: 'Observability' }));

    // The OTLP endpoint input is unique to the observability page.
    expect(await findByLabelText('OTLP endpoint')).toBeInTheDocument();
  });

  it('renders the Git page with the sync toggle and worktree settings', async () => {
    const { getByRole, findByTestId } = render(SettingsView, { onClose: vi.fn() });
    await fireEvent.click(getByRole('tab', { name: 'Git' }));

    expect(await findByTestId('settings-git-sync')).toBeInTheDocument();
    expect(await findByTestId('settings-git-worktrees')).toBeInTheDocument();
  });

  it('renders the Storage page with retention above the archive list', async () => {
    const { getByRole, findByTestId } = render(SettingsView, { onClose: vi.fn() });
    await fireEvent.click(getByRole('tab', { name: 'Storage' }));

    const retention = await findByTestId('settings-retention');
    const archived = await findByTestId('settings-archived-threads');
    expect(retention.compareDocumentPosition(archived)).toBe(
      Node.DOCUMENT_POSITION_FOLLOWING,
    );
  });

  it('renders built-in browser controls', async () => {
    const { getByRole, findByTestId } = render(SettingsView, { onClose: vi.fn() });
    await fireEvent.click(getByRole('tab', { name: 'Browser' }));
    expect(await findByTestId('settings-browser')).toBeInTheDocument();
    expect(getByRole('switch', { name: 'Toggle Built-in Browser Tools' })).toHaveAttribute('aria-checked', 'true');
  });

  it('requires confirmation before clearing browser site data', async () => {
    setBindingMock('ClearBrowserSiteData', async () => undefined);
    const { getByRole, findByRole } = render(SettingsView, { onClose: vi.fn() });
    await fireEvent.click(getByRole('tab', { name: 'Browser' }));
    await fireEvent.click(await findByRole('button', { name: 'Clear site data' }));
    expect(getBindingMock('ClearBrowserSiteData')).not.toHaveBeenCalled();
    await fireEvent.click(getByRole('button', { name: 'Clear now' }));
    expect(getBindingMock('ClearBrowserSiteData')).toHaveBeenCalledOnce();
  });

  it('renders the Keybindings page when multiple chords target the same command context', async () => {
    setBindingMock('GetKeybindings', async () => ({
      bindings: [
        {
          key: 'mod+n',
          command: 'thread.new',
          when: '!terminalFocus',
          defaultId: 'thread.new.primary',
          defaultKey: 'mod+n',
        },
        {
          key: 'mod+shift+o',
          command: 'thread.new',
          when: '!terminalFocus',
          defaultId: 'thread.new.alternate',
          defaultKey: 'mod+shift+o',
        },
      ],
    }));

    const { getByRole, findAllByText } = render(SettingsView, { onClose: vi.fn() });
    await fireEvent.click(getByRole('tab', { name: 'Keybindings' }));

    expect(getByRole('heading', { name: 'Keybindings' })).toBeInTheDocument();
    expect(await findAllByText('thread.new')).toHaveLength(2);
    expect(getByRole('button', { name: 'Ctrl+N' })).toBeInTheDocument();
    expect(getByRole('button', { name: 'Ctrl+Shift+O' })).toBeInTheDocument();
    expect(getByRole('tab', { name: 'Keybindings' }).getAttribute('aria-selected')).toBe('true');
  });

  it('keeps Theme as the default active tab', () => {
    const { getByRole } = render(SettingsView, { onClose: vi.fn() });
    expect(getByRole('tab', { name: 'Theme' }).getAttribute('aria-selected')).toBe('true');
  });

  it('rovers arrow/Home/End across group boundaries', async () => {
    // The walk passes through Computers, whose page reads the computer list
    // once its lazily loaded body has mounted.
    setBindingMock('ListBackends', async () => []);
    const { getByRole } = render(SettingsView, { onClose: vi.fn() });

    // Experimental → Computers crosses from the App cluster into Devices without
    // stopping on a group label.
    await fireEvent.keyDown(getByRole('tab', { name: 'Theme' }), { key: 'End' });
    expect(getByRole('tab', { name: 'Storage' }).getAttribute('aria-selected')).toBe('true');

    await fireEvent.keyDown(getByRole('tab', { name: 'Storage' }), { key: 'Home' });
    expect(getByRole('tab', { name: 'Theme' }).getAttribute('aria-selected')).toBe('true');

    await fireEvent.click(getByRole('tab', { name: 'Experimental' }));
    await fireEvent.keyDown(getByRole('tab', { name: 'Experimental' }), { key: 'ArrowDown' });
    expect(getByRole('tab', { name: 'Computers' }).getAttribute('aria-selected')).toBe('true');

    // ArrowDown wraps forward off the last tab back to the first, ArrowUp back.
    await fireEvent.click(getByRole('tab', { name: 'Storage' }));
    await fireEvent.keyDown(getByRole('tab', { name: 'Storage' }), { key: 'ArrowDown' });
    expect(getByRole('tab', { name: 'Theme' }).getAttribute('aria-selected')).toBe('true');
    await fireEvent.keyDown(getByRole('tab', { name: 'Theme' }), { key: 'ArrowUp' });
    expect(getByRole('tab', { name: 'Storage' }).getAttribute('aria-selected')).toBe('true');
  });
});

describe('<SettingsView> search', () => {
  beforeEach(async () => {
    await seed();
  });

  it('replaces the tabs with results while a query is typed, and restores them on clear', async () => {
    const { getByTestId, queryAllByRole, getAllByTestId, queryByTestId } = render(SettingsView, {
      onClose: vi.fn(),
    });
    const input = getByTestId('settings-search') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'font' } });

    expect(queryAllByRole('tab')).toHaveLength(0);
    const hits = getAllByTestId('settings-search-hit');
    expect(hits[0]).toHaveTextContent('UI font');
    expect(hits[0]).toHaveTextContent('Typography');

    await fireEvent.click(getByTestId('settings-search-clear'));
    expect(queryByTestId('settings-search-results')).toBeNull();
    expect(queryAllByRole('tab')).toHaveLength(settingsSectionIds().length);
  });

  it('opens the hit page and flashes the field', async () => {
    const { getByTestId, getAllByTestId, container } = render(SettingsView, { onClose: vi.fn() });
    const input = getByTestId('settings-search') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'low power' } });
    await fireEvent.click(getAllByTestId('settings-search-hit')[0]);

    expect(getByTestId('settings-page-header')).toHaveTextContent('Performance');
    await waitFor(() => {
      const field = container.querySelector('[data-settings-field="performance.low-power-mode"]');
      expect(field).not.toBeNull();
      expect(field!.classList.contains('settings-field-flash')).toBe(true);
    });
  });

  it('walks results with the arrow keys and opens the highlighted one on Enter', async () => {
    const { getByTestId, getAllByTestId } = render(SettingsView, { onClose: vi.fn() });
    const input = getByTestId('settings-search') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'font' } });
    await fireEvent.keyDown(input, { key: 'ArrowDown' });
    const hits = getAllByTestId('settings-search-hit');
    expect(hits[1].getAttribute('aria-selected')).toBe('true');
    expect(hits[1]).toHaveTextContent('Code font');

    await fireEvent.keyDown(input, { key: 'Enter' });
    expect(getByTestId('settings-page-header')).toHaveTextContent('Typography');
  });

  it('moves the highlight to the top when the results shrink under it', async () => {
    const { getByTestId, getAllByTestId } = render(SettingsView, { onClose: vi.fn() });
    const input = getByTestId('settings-search') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'font' } });
    const count = getAllByTestId('settings-search-hit').length;
    for (let i = 1; i < count; i++) await fireEvent.keyDown(input, { key: 'ArrowDown' });
    expect(getAllByTestId('settings-search-hit')[count - 1].getAttribute('aria-selected')).toBe('true');

    await fireEvent.input(input, { target: { value: 'code font' } });
    const narrowed = getAllByTestId('settings-search-hit');
    expect(narrowed.length).toBeLessThan(count);
    expect(narrowed[0].getAttribute('aria-selected')).toBe('true');
  });

  it('opens a page hit at the page itself', async () => {
    const { getByTestId, getAllByTestId } = render(SettingsView, { onClose: vi.fn() });
    const input = getByTestId('settings-search') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'keybind' } });
    await fireEvent.click(getAllByTestId('settings-search-hit')[0]);
    expect(getByTestId('settings-page-header')).toHaveTextContent('Keybindings');
  });

  it('clears the query on Escape and keeps the press from reaching the overlay', async () => {
    const { getByTestId, queryAllByRole } = render(SettingsView, { onClose: vi.fn() });
    const input = getByTestId('settings-search') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'font' } });

    const escape = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    input.dispatchEvent(escape);
    expect(escape.defaultPrevented).toBe(true);
    await waitFor(() => expect(queryAllByRole('tab')).toHaveLength(settingsSectionIds().length));

    // With no query the press is left alone so `settings.close` can act on it.
    const escapeAgain = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    input.dispatchEvent(escapeAgain);
    expect(escapeAgain.defaultPrevented).toBe(false);
  });

  it('says so when nothing matches', async () => {
    const { getByTestId } = render(SettingsView, { onClose: vi.fn() });
    const input = getByTestId('settings-search') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'qwertyuiop' } });
    expect(getByTestId('settings-search-results')).toHaveTextContent('No settings match.');
  });
});

describe('settings rail: provider update dots', () => {
  beforeEach(seed);

  it('follows the computer the view shows', async () => {
    stageBackend();
    await grantBackendScopes('laptop', SCOPES);
    listenProviderUpdates();
    const update = (provider: string, available: boolean) => ({
      provider, installedVersion: '1.0.0', latestVersion: '1.1.0', available, checkedAt: 1, run: { phase: 'idle' },
    });
    emitWailsEvent('provider:updates', [update('claude', false), update('codex', true)], REMOTE_BACKEND_UUID);
    const dot = () => document.querySelector<HTMLElement>('[data-testid="settings-rail-provider-update-dot"]');
    render(SettingsView, { onClose: vi.fn() });
    expect(dot()).toBeNull();
    setSettingsComputer('laptop');
    await waitFor(() => expect(dot()?.dataset.provider).toBe('codex'));
  });

  it('records refreshed state for the computer that loaded, not the computer switched to while in flight', async () => {
    stageBackend();
    await grantBackendScopes('laptop', SCOPES);
    await loadComputerSettings('laptop');

    let resolveHome!: (value: Settings) => void;
    let callCount = 0;
    setBindingMock('GetSettings', () => {
      callCount += 1;
      if (callCount === 1) {
        return new Promise<Settings>((resolve) => { resolveHome = resolve; });
      }
      return Promise.reject(new Error('offline'));
    });

    const { getByRole, findByText } = render(SettingsView, { onClose: vi.fn() });
    await fireEvent.click(getByRole('tab', { name: 'Git' }));
    await waitFor(() => expect(callCount).toBe(1));

    // Switch to the remote computer while Home's GetSettings is still in flight.
    setSettingsComputer('laptop');
    await waitFor(() => expect(callCount).toBe(2));
    expect(await findByText('Computer unavailable. Showing its last saved settings.')).toBeInTheDocument();

    // Home's earlier request now finishes: it must mark Home, not 'laptop'.
    resolveHome(BASE_SETTINGS);
    await Promise.resolve();
    await Promise.resolve();

    // Moving to another computer-scoped tab on 'laptop' must still attempt a fresh read.
    await fireEvent.click(getByRole('tab', { name: 'Browser' }));
    await waitFor(() => expect(callCount).toBe(3));
    expect(await findByText('Computer unavailable. Showing its last saved settings.')).toBeInTheDocument();
  });
});

describe('<SettingsView> Access & network computer', () => {
  beforeEach(seed);

  // A thread on another computer is selected. The rail opens Access &
  // network on this computer, so a network change never lands on the
  // other machine by accident; the picker still reaches it explicitly.
  it('opens on this computer from the rail, and on another one when picked', async () => {
    stageBackend();
    await grantBackendScopes('laptop', SCOPES);
    setSelectedBackend('laptop');
    // The page's own reads; what they answer is not this test's subject.
    setBindingMock('GetAccessOverview', async () => ({ devices: [], pendingPairings: [], audit: [] }));
    setBindingMock('GetNetworkSettings', async () => { throw new Error('offline'); });
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => []);
    const { getByRole, getByTestId } = render(SettingsView, { onClose: vi.fn() });
    await fireEvent.click(getByRole('tab', { name: 'Git' }));
    const picker = () => getByTestId('settings-page-header').querySelector('select') as HTMLSelectElement;
    expect(picker().value).toBe('laptop');

    await fireEvent.click(getByRole('tab', { name: 'Access & network' }));
    expect(picker().value).toBe(HOME_BACKEND);

    setSettingsComputer('laptop');
    await waitFor(() => expect(picker().value).toBe('laptop'));
  });

  async function stageLaptop(): Promise<void> {
    stageBackend();
    await grantBackendScopes('laptop', SCOPES);
    setBindingMock('GetAccessOverview', async () => ({ devices: [], pendingPairings: [], audit: [] }));
    setBindingMock('GetNetworkSettings', async () => { throw new Error('offline'); });
    setBindingMock('ListPasskeys', async () => []);
    setBindingMock('ListPasskeyHosts', async () => []);
  }

  // The rail's choice is the overlay's section, so a deep link from the
  // page it chose to the page the overlay last opened on still moves.
  it('follows a deep link to the section it was opened on after the rail moved', async () => {
    await stageLaptop();
    setBindingMock('ListBackends', async () => []);
    openSettingsOverlay('remote');
    const view = render(SettingsView, { onClose: vi.fn(), initialSection: getSettingsSection() });
    await fireEvent.click(view.getByRole('tab', { name: 'Computers' }));
    expect(getSettingsSection()).toBe('systems');
    await view.rerender({ onClose: vi.fn(), initialSection: getSettingsSection() });
    expect(await view.findByTestId('systems-section')).toBeInTheDocument();
    openSettingsOverlay('remote', 'laptop');
    await view.rerender({ onClose: vi.fn(), initialSection: getSettingsSection() });
    await waitFor(() => expect(view.getByRole('tab', { name: 'Access & network' })).toHaveAttribute('aria-selected', 'true'));
  });

  it('opens on the computer a deep link names', async () => {
    await stageLaptop();
    openSettingsOverlay('remote', 'laptop');
    const { getByTestId } = render(SettingsView, { onClose: vi.fn(), initialSection: 'remote' });
    const picker = getByTestId('settings-page-header').querySelector('select') as HTMLSelectElement;
    await waitFor(() => expect(picker.value).toBe('laptop'));
  });

  // The phone app has no computer of its own: it keeps the selected one.
  it('keeps the selected computer in the phone app', async () => {
    vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
    try {
      await stageLaptop();
      setSelectedBackend('laptop');
      const { getByTestId } = render(SettingsView, { onClose: vi.fn(), initialSection: 'remote' });
      const picker = getByTestId('settings-page-header').querySelector('select') as HTMLSelectElement;
      expect(picker.value).toBe('laptop');
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
