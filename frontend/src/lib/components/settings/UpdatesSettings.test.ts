import { afterEach, describe, expect, it, beforeEach, vi } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import UpdatesSettings from './UpdatesSettings.svelte';
import { getUpdateState } from '../../stores/updates.svelte';
import { initServiceUpdates } from '../../stores/serviceUpdate.svelte';
import { emitWailsEvent } from '../../../test/mocks/wailsio-runtime';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import {
  setApkOffer,
  setMainApkCheck,
  setApkUpdateDriver,
  setApkUpdatePhase,
  setApkUpdateProgress,
  type ApkUpdateActions,
} from '../../stores/apkUpdate.svelte';
import { PAGE_VERSION } from '../../pageVersion';

// The panel is a pure projection of the updates store — every RPC it can fire
// is behind a button press or the Other versions disclosure — so these tests drive
// the store directly. Only the cancel a button press sends is stubbed.
vi.mock('../../stores/bindings', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../stores/bindings')>()),
  CancelRestartToUpdate: vi.fn(),
  CloseTerminalsForUpdate: vi.fn(),
}));

import { CancelRestartToUpdate, CloseTerminalsForUpdate } from '../../stores/bindings';
import { pairWithScopes, resetToLocalPage } from '../../../test/helpers/scopes';
import { SCOPES } from '../../transport/scopes';

const mockCancelRestart = vi.mocked(CancelRestartToUpdate);
const mockCloseTerminals = vi.mocked(CloseTerminalsForUpdate);

describe('<UpdatesSettings>', () => {
  beforeEach(() => {
    mockCancelRestart.mockReset().mockResolvedValue(undefined);
    mockCloseTerminals.mockReset().mockResolvedValue(1);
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

    it('renders as an error callout first under the version it explains', () => {
      const s = getUpdateState();
      s.currentVersion = '1.0.0';
      s.phase = 'up-to-date';
      s.lastApplyFailure = notice;
      const { getByRole, getByText, getByTestId } = render(UpdatesSettings);
      const callout = getByRole('alert');
      expect(callout.textContent).toContain(notice);
      // Ordering is load-bearing: the notice explains the version the card's
      // header reports, so it sits right under it, above the card's status.
      expect(getByTestId('local-update').contains(callout)).toBe(true);
      const version = getByText('Running 1.0.0');
      const status = getByText('You’re on the latest version.');
      expect(version.compareDocumentPosition(callout) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
      expect(callout.compareDocumentPosition(status) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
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

    it('offers Close terminals beside Cancel only for a wait on terminals alone', async () => {
      const s = getUpdateState();
      s.phase = 'waiting';
      s.waitingFor = 'Waiting for workflows to finish…';
      const { queryByRole, getByRole, findByRole } = render(UpdatesSettings);
      expect(queryByRole('button', { name: 'Close terminals' })).toBeNull();
      s.waitingFor = waitingFor;
      s.waitingKind = 'terminals';
      const close = await findByRole('button', { name: 'Close terminals' });
      expect(getByRole('button', { name: 'Cancel restart' })).toBeTruthy();
      await fireEvent.click(close);
      expect(mockCloseTerminals).toHaveBeenCalledOnce();
    });

    it('says what Close terminals ends, only beside the button', async () => {
      const s = getUpdateState();
      s.phase = 'waiting';
      s.waitingFor = 'Waiting for workflows to finish…';
      const { queryByTestId, findByTestId } = render(UpdatesSettings);
      expect(queryByTestId('close-terminals-impact')).toBeNull();
      s.waitingFor = waitingFor;
      s.waitingKind = 'terminals';
      const impact = await findByTestId('close-terminals-impact');
      expect(impact.textContent?.trim()).toBe('Closes every open terminal on this computer and ends anything running in them.');
    });

    it('lets the actions wrap below the words on a narrow pane', () => {
      const s = getUpdateState();
      s.phase = 'waiting';
      s.waitingFor = waitingFor;
      s.waitingKind = 'terminals';
      const { getByTestId, getByRole } = render(UpdatesSettings);
      expect(getByTestId('update-restart-waiting').classList.contains('flex-wrap')).toBe(true);
      const actions = getByRole('button', { name: 'Cancel restart' }).parentElement as HTMLElement;
      expect(actions.classList.contains('shrink-0')).toBe(false);
      expect(actions.classList.contains('flex-wrap')).toBe(true);
    });

    it('hides Close terminals from a session that may not operate terminals', async () => {
      const s = getUpdateState();
      s.phase = 'waiting';
      s.waitingFor = waitingFor;
      s.waitingKind = 'terminals';
      await pairWithScopes(SCOPES.filter((scope) => scope !== 'terminal:operate'));
      try {
        const { queryByRole } = render(UpdatesSettings);
        expect(queryByRole('button', { name: 'Close terminals' })).toBeNull();
      } finally {
        resetToLocalPage();
      }
    });

    it('shows Close terminals busy, and a refused close as an error callout', () => {
      const s = getUpdateState();
      s.phase = 'waiting';
      s.waitingFor = waitingFor;
      s.waitingKind = 'terminals';
      s.closingTerminals = true;
      s.closeTerminalsError = 'No update is waiting for this computer’s terminals to close.';
      const { getByRole } = render(UpdatesSettings);
      expect((getByRole('button', { name: 'Closing terminals…' }) as HTMLButtonElement).disabled).toBe(true);
      expect(getByRole('alert').textContent).toContain('No update is waiting for this computer’s terminals to close.');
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

  // The phone app's own card: what it runs, and the APK a paired computer's
  // release published (stores/apkUpdate.svelte.ts).
  describe('on the phone app', () => {
    let actions: { [K in keyof ApkUpdateActions]: ReturnType<typeof vi.fn> };
    beforeEach(() => {
      vi.stubGlobal('Capacitor', { isNativePlatform: () => true, getPlatform: () => 'android' });
      getUpdateState().supported = false;
      actions = {
        install: vi.fn(async () => {}),
        checkMain: vi.fn(async () => {}),
        cancel: vi.fn(async () => {}),
        allowInstalls: vi.fn(async () => {}),
        confirm: vi.fn(async () => {}),
      };
    });
    afterEach(() => {
      vi.unstubAllGlobals();
    });

    it('is absent off the phone', () => {
      vi.unstubAllGlobals();
      const { queryByTestId } = render(UpdatesSettings);
      expect(queryByTestId('phone-update-card')).toBeNull();
    });

    it('links an older development phone to the main APK page', async () => {
      const open = setBindingMock('OpenExternalURL', async () => undefined);
      setMainApkCheck('manual');
      const { getByRole } = render(UpdatesSettings);
      await fireEvent.click(getByRole('button', { name: 'Open main builds' }));
      expect(open).toHaveBeenCalledExactlyOnceWith('https://github.com/randalmurphal/agent-overflow/releases/tag/android-main');
    });

    it('can retry a main check and install a prepared build from the phone card', async () => {
      setApkUpdateDriver(actions as unknown as ApkUpdateActions, { versionCode: 18, versionName: '1.4.0' });
      setMainApkCheck('unavailable');
      const { getByRole, findByRole, getByTestId } = render(UpdatesSettings);
      await fireEvent.click(getByRole('button', { name: 'Check for updates' }));
      expect(actions.checkMain).toHaveBeenCalledOnce();
      const offer = { version: 'main.348', shellBuild: 348, backendName: 'main', ready: true };
      setMainApkCheck('checked');
      setApkOffer(offer, true);
      await fireEvent.click(await findByRole('button', { name: 'Update and restart' }));
      expect(getByTestId('phone-update-card').textContent).toContain('Android build 348 from main is ready to install.');
      expect(actions.install).toHaveBeenCalledExactlyOnceWith(offer);
    });

    it('replaces the unsupported sentence with the installed build and web bundle', () => {
      setApkUpdateDriver(actions as unknown as ApkUpdateActions, { versionCode: 18, versionName: '1.4.0' });
      setApkOffer(null, true);
      const { getByTestId, container, queryByTestId } = render(UpdatesSettings);
      const card = getByTestId('phone-update-card');
      expect(card.textContent).toContain('App 1.4.0 (build 18)');
      expect(card.textContent).toContain(`Web bundle ${PAGE_VERSION}`);
      expect(card.textContent).toContain('up to date with your paired computers');
      expect(queryByTestId('phone-update-install')).toBeNull();
      expect(container.textContent).not.toContain('aren’t available');
    });

    it('does not claim up to date when no computer advertised an APK build', () => {
      setApkUpdateDriver(actions as unknown as ApkUpdateActions, { versionCode: 18, versionName: '1.4.0' });
      const { getByTestId } = render(UpdatesSettings);
      const card = getByTestId('phone-update-card');
      expect(card.textContent).not.toContain('up to date');
      expect(card.textContent).toContain('A newer phone app shows here when a paired computer runs a newer Agent Overflow release.');
    });

    it('says an APK without in-app updates cannot update itself, and links its releases', async () => {
      const open = setBindingMock('OpenExternalURL', async () => undefined);
      const { getByTestId } = render(UpdatesSettings);
      expect(getByTestId('phone-update-card').textContent).toContain('This app cannot update itself.');
      await fireEvent.click(getByTestId('phone-update-releases'));
      expect(open).toHaveBeenCalledExactlyOnceWith('https://github.com/randalmurphal/agent-overflow/releases/latest');
    });

    it('offers the advertised release and starts it on a tap', async () => {
      setApkUpdateDriver(actions as unknown as ApkUpdateActions, { versionCode: 18, versionName: '1.4.0' });
      setApkOffer({ version: '1.5.0', shellBuild: 19, backendName: 'Studio' }, true);
      const { getByTestId } = render(UpdatesSettings);
      expect(getByTestId('phone-update-card').textContent).toContain('Studio runs Agent Overflow 1.5.0');
      const button = getByTestId('phone-update-install');
      expect(button.textContent?.trim()).toBe('Update to v1.5.0');
      await fireEvent.click(button);
      expect(actions.install).toHaveBeenCalledExactlyOnceWith({ version: '1.5.0', shellBuild: 19, backendName: 'Studio' });
    });

    it('shows progress and Cancel while downloading', async () => {
      setApkUpdateDriver(actions as unknown as ApkUpdateActions, { versionCode: 18, versionName: '1.4.0' });
      setApkOffer({ version: '1.5.0', shellBuild: 19, backendName: 'Studio' }, true);
      setApkUpdatePhase('downloading');
      setApkUpdateProgress(5 * 1024 * 1024, 10 * 1024 * 1024);
      const { getByTestId, queryByTestId, container } = render(UpdatesSettings);
      expect(queryByTestId('phone-update-install')).toBeNull();
      expect(getByTestId('phone-update-progress').getAttribute('style')).toContain('width: 50%');
      expect(container.textContent).toContain('5.0 / 10.0 MB');
      expect(container.textContent).toContain('Installation requires your approval.');
      await fireEvent.click(getByTestId('phone-update-cancel'));
      expect(actions.cancel).toHaveBeenCalledOnce();
    });

    it('guides to the install permission and retries through it', async () => {
      setApkUpdateDriver(actions as unknown as ApkUpdateActions, { versionCode: 18, versionName: '1.4.0' });
      setApkOffer({ version: '1.5.0', shellBuild: 19, backendName: 'Studio' }, true);
      setApkUpdatePhase('permission-needed');
      const { getByTestId, queryByTestId } = render(UpdatesSettings);
      expect(queryByTestId('phone-update-install')).toBeNull();
      expect(getByTestId('phone-update-card').textContent).toContain('Android needs permission');
      await fireEvent.click(getByTestId('phone-update-allow'));
      expect(actions.allowInstalls).toHaveBeenCalledOnce();
    });

    it('never strands an update Android is waiting to have confirmed', async () => {
      setApkUpdateDriver(actions as unknown as ApkUpdateActions, { versionCode: 18, versionName: '1.4.0' });
      setApkOffer({ version: '1.5.0', shellBuild: 19, backendName: 'Studio' }, true);
      setApkUpdatePhase('confirm');
      const { getByTestId, queryByTestId } = render(UpdatesSettings);
      expect(getByTestId('phone-update-confirming').textContent).toContain('Android needs you to confirm the update.');
      expect(queryByTestId('phone-update-install')).toBeNull();
      await fireEvent.click(getByTestId('phone-update-confirm'));
      expect(actions.confirm).toHaveBeenCalledOnce();
      await fireEvent.click(getByTestId('phone-update-cancel'));
      expect(actions.cancel).toHaveBeenCalledOnce();
    });

    it('says what Android is doing while it installs', () => {
      setApkUpdateDriver(actions as unknown as ApkUpdateActions, { versionCode: 18, versionName: '1.4.0' });
      setApkOffer({ version: '1.5.0', shellBuild: 19, backendName: 'Studio' }, true);
      setApkUpdatePhase('installing');
      const { getByTestId, queryByTestId } = render(UpdatesSettings);
      expect(getByTestId('phone-update-installing').textContent).toContain('The app closes during installation.');
      expect(queryByTestId('phone-update-install')).toBeNull();
      expect(queryByTestId('phone-update-cancel')).toBeNull();
    });

    it('shows an installer failure verbatim and lets the person try again', () => {
      setApkUpdateDriver(actions as unknown as ApkUpdateActions, { versionCode: 18, versionName: '1.4.0' });
      setApkOffer({ version: '1.5.0', shellBuild: 19, backendName: 'Studio' }, true);
      setApkUpdatePhase('error', 'INSTALL_FAILED_UPDATE_INCOMPATIBLE: signatures do not match');
      const { getByRole, getByTestId } = render(UpdatesSettings);
      expect(getByRole('alert').textContent).toContain('INSTALL_FAILED_UPDATE_INCOMPATIBLE: signatures do not match');
      expect(getByTestId('phone-update-install')).not.toBeNull();
    });
  });
});
