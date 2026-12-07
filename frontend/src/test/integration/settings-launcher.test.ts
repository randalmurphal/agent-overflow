import { beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import App from '../../App.svelte';
// App imports these surfaces lazily. Loaded with the file, the cases wait for
// the mount rather than for a first import transforming the surface's
// component graph, which is load-dependent.
import '../../lib/components/settings/SettingsOverlay.svelte';
import '../../lib/components/settings/ClaudeSettings.svelte';
import '../../lib/components/workflows/WorkflowsPane.svelte';
import '../../lib/components/accounts/AccountSwitcher.svelte';
import {
  flush,
  installAnimateShim,
  installAppDefaults,
  resetAppState,
} from './_helpers';
import { setBindingMock } from '../mocks/bindings-app';
import { openSettingsOverlay } from '../../lib/stores/settingsOverlay.svelte';
import { toggleAccountSwitcher } from '../../lib/stores/accountSwitcher.svelte';
import {
  registerCommand,
  type CommandContext,
  type CommandFlags,
} from '../../lib/stores/commandRegistry.svelte';

beforeAll(installAnimateShim);

// Settings mounts as a LAYERED overlay (a sibling of PaneHost), not a surface
// that replaces the pane strip — so the pane tree stays mounted underneath and
// a close rebuilds nothing. `settings-overlay` is the card; the pane host must
// still be in the document while it is up.
const SETTINGS_TESTID = 'settings-overlay';

type Rendered = { getByTestId: (id: string) => HTMLElement };

async function openSettingsFromSidebar(rendered: Rendered) {
  await fireEvent.click(rendered.getByTestId('sidebar-settings-button'));
  await waitFor(() => {
    expect(rendered.getByTestId(SETTINGS_TESTID)).toBeInTheDocument();
  });
}

describe('App integration — settings launcher', () => {
  beforeEach(() => {
    resetAppState();
    installAppDefaults();
  });

  it('opens and closes settings from the sidebar footer button', async () => {
    const rendered = render(App);
    await flush(10);

    await openSettingsFromSidebar(rendered);
    expect(rendered.getByRole('tab', { name: 'Theme' })).toBeInTheDocument();
    // The whole point of the layered mount: the pane strip is never unmounted.
    expect(rendered.getByTestId('pane-host')).toBeInTheDocument();

    await fireEvent.click(rendered.getByRole('button', { name: 'Close Settings' }));

    await waitFor(() => {
      expect(rendered.queryByTestId(SETTINGS_TESTID)).not.toBeInTheDocument();
    });
    expect(rendered.getByTestId('pane-host')).toBeInTheDocument();
  });

  it('opens with focus on the card, not the search field, so no keyboard is raised', async () => {
    const rendered = render(App);
    await flush(10);

    await openSettingsFromSidebar(rendered);
    await flush(2);

    const card = rendered.getByTestId(SETTINGS_TESTID);
    expect(document.activeElement).toBe(card);
    expect(rendered.getByTestId('settings-search')).not.toBe(document.activeElement);
  });

  it('closes settings on a scrim click', async () => {
    const rendered = render(App);
    await flush(10);

    await openSettingsFromSidebar(rendered);
    await fireEvent.click(rendered.getByTestId('settings-overlay-scrim'));

    await waitFor(() => {
      expect(rendered.queryByTestId(SETTINGS_TESTID)).not.toBeInTheDocument();
    });
  });

  // Deep links (the context-window meter, `/config`, the account switcher's
  // empty state) call the store directly — App has no listener of its own to
  // route them through any more.
  it('opens the requested settings section from a deep link while mounted', async () => {
    // The Observability page reads whether tracing is on, and was at launch.
    setBindingMock('GetObservabilityTracing', async () => ({ value: false, launched: false }));
    const rendered = render(App);
    await flush(10);

    openSettingsOverlay('claude');

    await waitFor(() => {
      expect(rendered.getByTestId(SETTINGS_TESTID)).toBeInTheDocument();
      expect(rendered.getByRole('tab', { name: 'Claude Code' })).toHaveAttribute('aria-selected', 'true');
    });

    openSettingsOverlay('observability');

    await waitFor(() => {
      expect(rendered.getByRole('tab', { name: 'Observability' })).toHaveAttribute('aria-selected', 'true');
    });
  });

  // The launch check's answer reaches the sidebar as a button of its own,
  // which opens Settings on the Updates page rather than wherever Settings
  // was last.
  it('offers Update in the sidebar once a release is found, and opens Updates from it', async () => {
    setBindingMock('CheckForUpdate', async () => ({
      supported: true,
      available: true,
      currentVersion: '1.0.0',
      latestVersion: '2.0.0',
    }));
    const rendered = render(App);

    const update = await waitFor(() => rendered.getByTestId('sidebar-update-button'));
    expect(update).toHaveTextContent('Update');
    await fireEvent.click(update);

    await waitFor(() => {
      expect(rendered.getByTestId(SETTINGS_TESTID)).toBeInTheDocument();
      expect(rendered.getByRole('tab', { name: /^Updates/ })).toHaveAttribute('aria-selected', 'true');
    });
    expect(rendered.getByText('Version 2.0.0 available')).toBeInTheDocument();
  });

  // Esc is keybinding-driven (`settings.close`, gated on `settingsOpen`). The
  // command is editableReachable so the chord survives a focused text field,
  // and the store's closer blurs BEFORE unmounting — settings fields commit on
  // blur, so unmounting a focused input would silently drop its edit.
  it('esc closes settings from inside a text field, blurring it first', async () => {
    // The Claude Code page checks for a newer CLI as it opens.
    setBindingMock('CheckProviderUpdates', async () => []);
    setBindingMock('GetKeybindings', async () => ({
      bindings: [{ key: 'esc', command: 'settings.close', when: 'settingsOpen' }],
    }));
    const rendered = render(App);
    await flush(10);
    const keybindings = await import('../../lib/stores/keybindings.svelte');
    await keybindings.loadKeybindings();

    await openSettingsFromSidebar(rendered);

    // Any settings text input will do; the Claude Code page's binary path is
    // enough to prove the editable-target path.
    await fireEvent.click(rendered.getByRole('tab', { name: 'Claude Code' }));
    const input = await waitFor(() => {
      const found = rendered.container.querySelector<HTMLInputElement>(
        '[data-testid="settings-overlay"] input[type="text"]',
      );
      if (!found) throw new Error('expected a settings text input');
      return found;
    });

    let blurredWhileMounted: boolean | null = null;
    input.addEventListener('blur', () => {
      blurredWhileMounted = rendered.queryByTestId(SETTINGS_TESTID) !== null;
    });
    input.focus();
    expect(document.activeElement).toBe(input);

    await fireEvent.keyDown(input, { key: 'Escape' });
    await flush();

    await waitFor(() => {
      expect(rendered.queryByTestId(SETTINGS_TESTID)).not.toBeInTheDocument();
    });
    expect(blurredWhileMounted).toBe(true);
  });

  // Settings is a layer over the pane strip; the workflows tool pane is IN the
  // strip. Opening a tool closes settings so the tool is not hidden under it,
  // and opening settings over the pane leaves the pane mounted underneath.
  it('closes settings when the workflows pane opens, and keeps the pane under settings', async () => {
    // The workflows pane lists the workflow runs: none.
    setBindingMock('WorkflowListItems', async () => []);
    const rendered = render(App);
    await flush(10);

    await openSettingsFromSidebar(rendered);
    await fireEvent.click(rendered.getByTestId('sidebar-tool-workflows'));
    await waitFor(() => {
      expect(rendered.queryByTestId(SETTINGS_TESTID)).not.toBeInTheDocument();
      expect(rendered.getByTestId('workflows-pane')).toBeInTheDocument();
    });

    openSettingsOverlay('theme');
    await waitFor(() => {
      expect(rendered.getByTestId(SETTINGS_TESTID)).toBeInTheDocument();
    });
    expect(rendered.getByTestId('workflows-pane')).toBeInTheDocument();
  });
});

// --- the overlay → anyModalOpen link ---
//
// App is the only place that assembles `anyModalOpen`, and the whole Esc
// vocabulary hangs off it: `settings.close` is gated on `settingsOpen` while
// `thread.interrupt` is gated on `!anyModalOpen`, so an open settings surface
// that did not ALSO read as a modal would make one Esc match both. Same for
// the account switcher, which owns its own Esc through Modal. Nothing else in
// the suite reads App's assembled context, so the probe below binds a command
// to a chord and captures the context App dispatches it with.

const PROBE_COMMAND = 'test.probeAppContext';
const PROBE_KEY = 'f9';

async function captureAppFlags(): Promise<CommandFlags> {
  const sink: { flags: CommandFlags | null } = { flags: null };
  registerCommand({
    id: PROBE_COMMAND,
    label: 'Test: Probe App Context',
    // The overlays hold focus, so the chord has to survive an editable target.
    editableReachable: true,
    run: (ctx: CommandContext) => {
      sink.flags = ctx.flags;
    },
  });
  await fireEvent.keyDown(document.body, { key: 'F9' });
  if (!sink.flags) throw new Error('probe command did not run');
  return sink.flags;
}

describe('App integration — overlay modal flags', () => {
  beforeEach(() => {
    resetAppState();
    installAppDefaults();
    setBindingMock('GetKeybindings', async () => ({
      bindings: [{ key: PROBE_KEY, command: PROBE_COMMAND }],
    }));
  });

  it('reads an open settings overlay as both settingsOpen and anyModalOpen', async () => {
    render(App);
    await flush(10);
    const keybindings = await import('../../lib/stores/keybindings.svelte');
    await keybindings.loadKeybindings();

    expect(await captureAppFlags()).toMatchObject({
      settingsOpen: false,
      anyModalOpen: false,
    });

    openSettingsOverlay('theme');
    await flush();

    expect(await captureAppFlags()).toMatchObject({
      settingsOpen: true,
      anyModalOpen: true,
    });
  });

  // Type-to-focus and the workflows chords read these off App's own context.
  it('reads a focused workflows pane as a focused tool pane', async () => {
    // The workflows pane lists the workflow runs: none.
    setBindingMock('WorkflowListItems', async () => []);
    const rendered = render(App);
    await flush(10);
    const keybindings = await import('../../lib/stores/keybindings.svelte');
    await keybindings.loadKeybindings();

    expect(await captureAppFlags()).toMatchObject({ toolPaneFocused: false, workflowsPaneFocused: false });

    await fireEvent.click(rendered.getByTestId('sidebar-tool-workflows'));
    await waitFor(() => expect(rendered.getByTestId('workflows-pane')).toBeInTheDocument());

    expect(await captureAppFlags()).toMatchObject({
      toolPaneFocused: true,
      workflowsPaneFocused: true,
      toolDetailOpen: false,
    });
  });

  it('reads an open account switcher as anyModalOpen and anyPickerOpen', async () => {
    render(App);
    await flush(10);
    const keybindings = await import('../../lib/stores/keybindings.svelte');
    await keybindings.loadKeybindings();

    toggleAccountSwitcher();
    await flush();

    expect(await captureAppFlags()).toMatchObject({
      anyModalOpen: true,
      anyPickerOpen: true,
    });
  });
});
