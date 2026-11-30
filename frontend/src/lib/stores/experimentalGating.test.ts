import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import ToolPane from '../components/panes/ToolPane.svelte';
import TicketPane from '../components/panes/TicketPane.svelte';
import SettingsView from '../components/settings/SettingsView.svelte';
import TrackerConnectionsSettings from '../components/settings/TrackerConnectionsSettings.svelte';
import ToolsRow from '../components/sidebar/ToolsRow.svelte';
import { applySettingsSnapshot, updateSettingsPatch } from './settings.svelte';
import { trackersOn } from './trackers.svelte';
import { isToolAvailable } from './toolPanes.svelte';
import { getSettingsSection, isSettingsOpen, resetSettingsOverlayForTest } from './settingsOverlay.svelte';
import { resetPaneLayoutForTest, setPaneLayoutItemsForTest } from './paneLayout.svelte';
import { restoreTicketPane, resetTicketPanesForTest } from './ticketPanes.svelte';
import { searchHitKey, searchSettings } from '../components/settings/settingsSearch';
import { HOME_BACKEND } from '../transport/backendKey';
import { makeSettings } from '../../test/helpers/settings';
import { seedSettingsPages } from '../../test/helpers/settingsPages';
import { getBindingMock, setBindingMock } from '../../test/mocks/bindings-app';

describe('experimental feature gating', () => {
  afterEach(() => {
    resetSettingsOverlayForTest();
    resetPaneLayoutForTest();
    resetTicketPanesForTest();
  });

  it('hides the Issues tool from isToolAvailable and ToolsRow while issueTrackersEnabled is off, and shows it when on', async () => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: false }));
    expect(isToolAvailable('issues')).toBe(false);
    const view = render(ToolsRow);
    expect(view.queryByTestId('sidebar-tool-issues')).toBeNull();

    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
    await tick();
    expect(isToolAvailable('issues')).toBe(true);
    expect(view.queryByTestId('sidebar-tool-issues')).not.toBeNull();
  });

  it('keeps an open Issues tool pane showing a disabled notice and links to Experimental settings', async () => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: false }));
    setPaneLayoutItemsForTest([{ id: 'tool-issues', paneId: 'tool-issues', kind: 'issues', widthPx: 500 }]);
    const view = render(ToolPane, { props: { paneId: 'tool-issues', kind: 'issues' } });
    const notice = await view.findByTestId('tool-pane-disabled');
    expect(notice.textContent).toContain('Issue trackers are turned off in Settings > Experimental.');

    await fireEvent.click(view.getByRole('button', { name: 'Open Experimental settings' }));
    expect(isSettingsOpen()).toBe(true);
    expect(getSettingsSection()).toBe('experimental');
  });

  it('keeps an open Ticket pane showing a disabled notice without calling tracker RPCs', async () => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: false }));
    const paneId = 'ticket-abc';
    restoreTicketPane(paneId, { backend: HOME_BACKEND, connection: 'c1', issue: '1001' });
    setPaneLayoutItemsForTest([{ id: paneId, paneId, kind: 'ticket', widthPx: 500 }]);

    const view = render(TicketPane, { props: { paneId } });
    const notice = await view.findByTestId('ticket-pane-disabled');
    expect(notice.textContent).toContain('Issue trackers are turned off in Settings > Experimental.');

    await fireEvent.click(view.getByRole('button', { name: 'Open Experimental settings' }));
    expect(isSettingsOpen()).toBe(true);
    expect(getSettingsSection()).toBe('experimental');
  });

  it('updates Settings rail and search reactively when issueTrackersEnabled toggles', async () => {
    await seedSettingsPages();
    const view = render(SettingsView, { onClose: vi.fn() });

    expect(view.queryByRole('tab', { name: 'Experimental' })).not.toBeNull();
    expect(view.queryByRole('tab', { name: 'Assistants' })).toBeNull();
    expect(view.queryByRole('tab', { name: 'Connections' })).toBeNull();
    expect(searchSettings('jira').map(searchHitKey)).toEqual(['experimental.issue-trackers']);
    expect(searchSettings('assistants').map(searchHitKey)).toContain('experimental.assistants');

    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
    await waitFor(() => expect(view.queryByRole('tab', { name: 'Connections' })).not.toBeNull());
    expect(searchSettings('jira').map(searchHitKey)).toContain('page:tracker-connections');

    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: false }));
    await waitFor(() => expect(view.queryByRole('tab', { name: 'Connections' })).toBeNull());
    expect(searchSettings('jira').map(searchHitKey)).toEqual(['experimental.issue-trackers']);
  });

  it('issues no TrackerConnections RPC when a tracker settings page mounts while disabled', async () => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: false }));
    setBindingMock('TrackerConnections', async () => []);
    const view = render(TrackerConnectionsSettings);
    expect((await view.findByTestId('settings-tracker-connections-disabled')).textContent).toContain(
      'Issue trackers are turned off in Settings > Experimental.',
    );
    expect(getBindingMock('TrackerConnections')).not.toHaveBeenCalled();
  });

  it('waits for UpdateSettings to settle before enabling trackers, but disables immediately', async () => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: false }));
    let resolveEnable!: (value: ReturnType<typeof makeSettings>) => void;
    setBindingMock(
      'UpdateSettings',
      () => new Promise((resolve) => { resolveEnable = resolve; }),
    );

    const enabling = updateSettingsPatch({ issueTrackersEnabled: true });
    expect(trackersOn(HOME_BACKEND)).toBe(false);

    resolveEnable(makeSettings({ issueTrackersEnabled: true }));
    await enabling;
    expect(trackersOn(HOME_BACKEND)).toBe(true);

    let resolveDisable!: (value: ReturnType<typeof makeSettings>) => void;
    setBindingMock(
      'UpdateSettings',
      () => new Promise((resolve) => { resolveDisable = resolve; }),
    );
    const disabling = updateSettingsPatch({ issueTrackersEnabled: false });
    expect(trackersOn(HOME_BACKEND)).toBe(false);

    resolveDisable(makeSettings({ issueTrackersEnabled: false }));
    await disabling;
    expect(trackersOn(HOME_BACKEND)).toBe(false);
  });
});
