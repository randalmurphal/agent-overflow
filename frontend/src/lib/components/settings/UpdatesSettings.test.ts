import { describe, expect, it, beforeEach, vi } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import UpdatesSettings from './UpdatesSettings.svelte';
import { getUpdateState } from '../../stores/updates.svelte';
import { initServiceUpdates } from '../../stores/serviceUpdate.svelte';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';

// The panel is a pure projection of the updates store — every RPC it can fire
// is behind a button press or the Advanced disclosure — so these tests drive
// the store directly. Only the cancel a button press sends is stubbed.
vi.mock('../../stores/bindings', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../stores/bindings')>()),
  CancelRestartToUpdate: vi.fn(),
}));

import { CancelRestartToUpdate } from '../../stores/bindings';

const mockCancelRestart = vi.mocked(CancelRestartToUpdate);

describe('<UpdatesSettings>', () => {
  beforeEach(() => {
    mockCancelRestart.mockReset().mockResolvedValue(undefined);
  });

  describe('unsupported copy', () => {
    it('keeps the sentences spaced when a current version is known', () => {
      // Regression: the second sentence used to live inside an {#if}, whose
      // block boundary ate the separating space ("…this build.You’re running").
      const s = getUpdateState();
      s.supported = false;
      s.currentVersion = '0.0.9';
      const { container } = render(UpdatesSettings);
      expect(container.textContent).toContain(
        'In-app updates aren’t available for this build. You’re running version 0.0.9.',
      );
    });

    it('leaves the sentence out where the computers below can be updated', async () => {
      const s = getUpdateState();
      s.supported = false;
      s.currentVersion = '0.0.9';
      initServiceUpdates();
      const { container, findByTestId } = render(UpdatesSettings);
      emitWailsEvent('service:update-status', {
        supervised: false, remoteUpdatable: true, available: true, currentVersion: '0.0.9', phase: 'idle',
      });
      await findByTestId('machine-update');
      expect(container.textContent).not.toContain('aren’t available');
    });

    it('renders the first sentence alone when no version is known', () => {
      const s = getUpdateState();
      s.supported = false;
      s.currentVersion = '';
      const { container } = render(UpdatesSettings);
      expect(container.textContent).toContain('In-app updates aren’t available for this build.');
      expect(container.textContent).not.toContain('You’re running version');
    });
  });

  describe('download progress', () => {
    it('shows received and total megabytes when the release names its size', () => {
      const s = getUpdateState();
      s.phase = 'downloading';
      s.written = 5 * 1024 * 1024;
      s.total = 20 * 1024 * 1024;
      const { container } = render(UpdatesSettings);
      expect(container.textContent).toContain('5.0 / 20.0 MB');
    });

    it('shows the megabytes received when the release names no size', () => {
      const s = getUpdateState();
      s.phase = 'downloading';
      s.written = 5 * 1024 * 1024;
      s.total = 0;
      const { container } = render(UpdatesSettings);
      expect(container.textContent).toContain('5.0 MB');
      expect(container.textContent).not.toContain(' / ');
    });
  });

  describe('release notes', () => {
    it('shows the available release’s notes in a disclosure, and nothing without notes', () => {
      const s = getUpdateState();
      s.supported = true;
      s.phase = 'available';
      s.latestVersion = '2.0.0';
      s.releaseNotes = '## Fixes\n- The thing';
      const view = render(UpdatesSettings);
      const summary = view.getByText('Release notes');
      expect(summary.tagName).toBe('SUMMARY');
      expect(summary.closest('details')?.querySelector('pre')?.textContent).toBe('## Fixes\n- The thing');
      view.unmount();

      s.releaseNotes = '';
      const bare = render(UpdatesSettings);
      expect(bare.queryByText('Release notes')).toBeNull();
    });
  });

  describe('last-apply-failure notice', () => {
    const notice = 'Update to 2.0.0 didn’t apply — still running 1.0.0.';

    it('renders as an error callout above the current-version card', () => {
      const s = getUpdateState();
      s.currentVersion = '1.0.0';
      s.lastApplyFailure = notice;
      const { getByRole, getByText } = render(UpdatesSettings);
      const callout = getByRole('alert');
      expect(callout.textContent).toContain(notice);
      // Ordering is load-bearing: the notice explains the version the card
      // right below it is reporting.
      const card = getByText('Current version');
      expect(callout.compareDocumentPosition(card) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    });

    it('stays visible while an update is downloading', () => {
      const s = getUpdateState();
      s.lastApplyFailure = notice;
      s.phase = 'downloading';
      const { getByRole } = render(UpdatesSettings);
      expect(getByRole('alert').textContent).toContain(notice);
    });

    it('renders nothing when empty', () => {
      getUpdateState().currentVersion = '1.0.0';
      const { queryByRole } = render(UpdatesSettings);
      expect(queryByRole('alert')).toBeNull();
    });

    it('is hidden on a session that does not support updates', () => {
      const s = getUpdateState();
      s.supported = false;
      s.lastApplyFailure = notice;
      const { queryByRole, container } = render(UpdatesSettings);
      expect(queryByRole('alert')).toBeNull();
      expect(container.textContent).not.toContain(notice);
    });
  });

  describe('error-phase recovery', () => {
    it('leaves Check for updates enabled so a failed install can be retried', () => {
      const s = getUpdateState();
      s.phase = 'error';
      s.error = 'Update install failed: swap failed';
      const { getByRole } = render(UpdatesSettings);
      const button = getByRole('button', { name: 'Check for updates' }) as HTMLButtonElement;
      expect(button.disabled).toBe(false);
    });
  });

  describe('waiting phase', () => {
    const waitingFor = 'Close this computer’s terminals to finish the update.';

    it('names what the restart waits for and offers Cancel in place of Restart', () => {
      const s = getUpdateState();
      s.phase = 'waiting';
      s.waitingFor = waitingFor;
      const { getByTestId, queryByRole, getByRole } = render(UpdatesSettings);
      expect(getByTestId('update-restart-waiting').textContent).toContain(waitingFor);
      expect(queryByRole('button', { name: 'Restart to update' })).toBeNull();
      const cancel = getByRole('button', { name: 'Cancel restart' }) as HTMLButtonElement;
      expect(cancel.disabled).toBe(false);
      const check = getByRole('button', { name: 'Check for updates' }) as HTMLButtonElement;
      expect(check.disabled).toBe(true);
    });

    it('cancels back to the Restart button', async () => {
      const s = getUpdateState();
      s.phase = 'waiting';
      s.waitingFor = waitingFor;
      const { getByRole, findByRole, queryByTestId } = render(UpdatesSettings);
      await fireEvent.click(getByRole('button', { name: 'Cancel restart' }));
      expect(mockCancelRestart).toHaveBeenCalledOnce();
      await findByRole('button', { name: 'Restart to update' });
      expect(queryByTestId('update-restart-waiting')).toBeNull();
    });

    it('disables Cancel while the cancel is in flight', () => {
      const s = getUpdateState();
      s.phase = 'waiting';
      s.canceling = true;
      const { getByRole } = render(UpdatesSettings);
      const cancel = getByRole('button', { name: 'Canceling…' }) as HTMLButtonElement;
      expect(cancel.disabled).toBe(true);
    });

    it('shows a refused cancel as an error callout', () => {
      const s = getUpdateState();
      s.phase = 'waiting';
      s.cancelError = 'The update is already restarting.';
      const { getByRole } = render(UpdatesSettings);
      expect(getByRole('alert').textContent).toContain('The update is already restarting.');
    });
  });

  describe('restarting phase', () => {
    it('replaces the Restart button with the in-progress copy and fences the check', () => {
      // On the WSL build the Windows launcher owns the swap and can spend a
      // couple of minutes on it after RestartToUpdate returns; no update
      // action may be reachable in that window.
      const s = getUpdateState();
      s.phase = 'restarting';
      const { container, queryByRole, getByRole } = render(UpdatesSettings);
      expect(container.textContent).toContain('Restarting to apply the update…');
      expect(queryByRole('button', { name: 'Restart to update' })).toBeNull();
      const check = getByRole('button', { name: 'Check for updates' }) as HTMLButtonElement;
      expect(check.disabled).toBe(true);
    });
  });
});
