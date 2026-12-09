import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';

// The store reaches the backend through these RPC wrappers; replace them so
// each test controls their resolution. An importOriginal spread rather than
// a factory (frontend/AGENTS.md § Testing): the badge predicate now reads the
// service-update store beside this one, and a factory would hand that store
// `undefined` for every RPC it imports.
vi.mock('./bindings', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./bindings')>()),
  CheckForUpdate: vi.fn(),
  ListReleases: vi.fn(),
  DownloadUpdate: vi.fn(),
  RestartToUpdate: vi.fn(),
  CancelRestartToUpdate: vi.fn(),
  CloseTerminalsForUpdate: vi.fn(),
}));

import {
  CheckForUpdate,
  ListReleases,
  DownloadUpdate,
  RestartToUpdate,
  CancelRestartToUpdate,
  CloseTerminalsForUpdate,
} from './bindings';
import { DisconnectedError, TransportError } from '../transport/wsClient';
import { SCOPES, __resetScopesForTest, setPageGrantsFromBootstrap } from '../transport/scopes';
import {
  getUpdateState,
  hasPendingUpdate,
  isDownloadInFlight,
  isUpdateFlowBusy,
  runUpdateCheck,
  startUpdateDownload,
  restartForUpdate,
  cancelRestartForUpdate,
  resyncUpdaterAfterGap,
  initUpdates,
  UPDATE_CHECK_INTERVAL_MS,
  type ReleaseSummary,
} from './updates.svelte';
import {
  canCloseTerminalsForUpdate,
  canInstallSelected,
  closeTerminalsForUpdate,
  loadVersions,
  selectedVersion,
  selectVersion,
} from './updateActions';
import { initServiceUpdates } from './serviceUpdate.svelte';
import { takePinnedBackend } from '../transport/backends';
import { HOME_BACKEND } from '../transport/backendKey';
import { pairWithScopes, resetToLocalPage } from '../../test/helpers/scopes';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { deferred } from '../../test/helpers/providerAccounts';
import { resetRegistry } from '../../test/resetRegistry';
import {
  emitWailsEvent,
  wailsListenerCount,
} from '../../test/mocks/wailsio-runtime';

const mockCheck = vi.mocked(CheckForUpdate);
const mockList = vi.mocked(ListReleases);
const mockDownload = vi.mocked(DownloadUpdate);
const mockRestart = vi.mocked(RestartToUpdate);
const mockCancelRestart = vi.mocked(CancelRestartToUpdate);
const mockCloseTerminals = vi.mocked(CloseTerminalsForUpdate);

function release(tag: string, overrides: Partial<ReleaseSummary> = {}): ReleaseSummary {
  return {
    tag,
    version: tag.replace(/^v/, ''),
    name: '',
    publishedAt: '',
    prerelease: false,
    isLatest: false,
    isCurrent: false,
    isOlder: false,
    ...overrides,
  } as ReleaseSummary;
}

// One macrotask flush so a fire-and-forget runUpdateCheck() (the launch check
// inside initUpdates) settles before assertions.
const tick = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

interface Availability {
  supported: boolean;
  available: boolean;
  currentVersion: string;
  latestVersion?: string;
  releaseName?: string;
  releaseNotes?: string;
  lastApplyFailure?: string;
  checkError?: string;
  restartWaitingFor?: string;
  restartWaitingKind?: string;
  restartingTo?: string;
}

function availability(overrides: Partial<Availability> = {}): Availability {
  return { supported: true, available: false, currentVersion: '1.0.0', ...overrides };
}

// The updater RPCs carry `//ao:scope host`, which no session may be granted,
// so an off-host caller is refused with `scope_required` naming it
// (internal/transport/authorize.go). This is that rejection as the wsClient
// surfaces it.
function hostScopeRefused(): Error {
  return new TransportError('scope_required', 'not authorized', { scope: 'host' });
}

// A backend older than this bundle refused the same call by NAME, with the
// envelope it uses for an unregistered method. A tab that outlived an update
// still has to read it as "not available here".
function methodNotFound(): Error {
  return Object.assign(new Error('method not registered'), {
    name: 'TransportError',
    code: 'method_not_found',
  });
}

// A method that ran and returned an error carries a different code — the
// discriminator must not confuse the two.
function methodError(message: string): Error {
  return Object.assign(new Error(message), { name: 'TransportError', code: 'method_error' });
}

describe('updates store', () => {
  beforeEach(() => {
    mockCheck.mockReset();
    mockList.mockReset().mockResolvedValue([]);
    mockDownload.mockReset().mockResolvedValue(undefined);
    mockRestart.mockReset().mockResolvedValue(undefined);
    mockCancelRestart.mockReset().mockResolvedValue(undefined);
    mockCloseTerminals.mockReset().mockResolvedValue(1);
  });

  describe('isDownloadInFlight', () => {
    it('is true only for the active download/verify/install phases', () => {
      expect(isDownloadInFlight('downloading')).toBe(true);
      expect(isDownloadInFlight('verifying')).toBe(true);
      expect(isDownloadInFlight('installing')).toBe(true);
      expect(isDownloadInFlight('available')).toBe(false);
      expect(isDownloadInFlight('ready')).toBe(false);
      expect(isDownloadInFlight('restarting')).toBe(false);
      expect(isDownloadInFlight('idle')).toBe(false);
    });
  });

  describe('isUpdateFlowBusy', () => {
    it('covers every mid-action phase and leaves the resting ones actionable', () => {
      // The one predicate every action entry point gates on; a phase missing
      // from it re-opens the double-fire bugs the guards exist to prevent.
      for (const busy of ['checking', 'downloading', 'verifying', 'installing', 'ready', 'waiting', 'restarting'] as const) {
        expect(isUpdateFlowBusy(busy)).toBe(true);
      }
      for (const resting of ['idle', 'available', 'up-to-date', 'error'] as const) {
        expect(isUpdateFlowBusy(resting)).toBe(false);
      }
    });
  });

  describe('runUpdateCheck', () => {
    it('waits for the manifest before judging host presence', async () => {
      // The launch check starts from initUpdates, before the WS client has
      // fetched the manifest; judging on the placeholder marked every launch
      // of the merged build unsupported.
      __resetScopesForTest();
      mockCheck.mockResolvedValue(availability({ available: false }));
      const running = runUpdateCheck();
      await tick();
      expect(mockCheck).not.toHaveBeenCalled();
      expect(getUpdateState().supported).toBe(true);

      setPageGrantsFromBootstrap(false);
      await running;
      expect(mockCheck).toHaveBeenCalledTimes(1);
      expect(getUpdateState().phase).toBe('up-to-date');
    });

    it('flips to "available" and records release metadata when an update exists', async () => {
      mockCheck.mockResolvedValue(
        availability({
          available: true,
          latestVersion: '2.0.0',
          releaseName: 'Big Release',
          releaseNotes: 'notes here',
        }),
      );
      await runUpdateCheck();
      const s = getUpdateState();
      expect(s.phase).toBe('available');
      expect(s.latestVersion).toBe('2.0.0');
      expect(s.releaseName).toBe('Big Release');
      expect(s.releaseNotes).toBe('notes here');
      expect(s.currentVersion).toBe('1.0.0');
    });

    it('flips to "up-to-date" and clears a stale latestVersion when none exists', async () => {
      getUpdateState().latestVersion = 'stale';
      mockCheck.mockResolvedValue(availability({ available: false }));
      await runUpdateCheck();
      const s = getUpdateState();
      expect(s.phase).toBe('up-to-date');
      expect(s.latestVersion).toBe('');
    });

    it('marks unsupported builds and hides the section', async () => {
      mockCheck.mockResolvedValue(availability({ supported: false, currentVersion: 'dev' }));
      await runUpdateCheck();
      const s = getUpdateState();
      expect(s.supported).toBe(false);
      expect(s.phase).toBe('idle');
      expect(hasPendingUpdate()).toBe(false);
    });

    it('surfaces a backend-reported checkError as the error phase', async () => {
      // The backend carries a failed release check as result state rather than
      // an RPC error, so the network-independent fields still arrive.
      mockCheck.mockResolvedValue(
        availability({ checkError: 'check for update: github unreachable' }),
      );
      await runUpdateCheck();
      const s = getUpdateState();
      expect(s.phase).toBe('error');
      expect(s.error).not.toBe('');
      expect(s.supported).toBe(true);
    });

    it('clears stale release metadata when a build turns out to be unsupported', async () => {
      // A supported check followed by an unsupported one must not leave the
      // "version X available" card's data behind the hidden section.
      mockCheck.mockResolvedValue(
        availability({ available: true, latestVersion: '2.0.0', releaseName: 'Big', releaseNotes: 'n' }),
      );
      await runUpdateCheck();
      mockCheck.mockResolvedValue(availability({ supported: false }));
      await runUpdateCheck();
      const s = getUpdateState();
      expect(s.supported).toBe(false);
      expect(s.latestVersion).toBe('');
      expect(s.releaseName).toBe('');
      expect(s.releaseNotes).toBe('');
    });

    // A re-check from "ready" would re-resolve the same release and demote
    // the user from "Restart to update" back to "Download" even though the
    // staged build is still valid.
    it.each([
      ['does NOT re-check while a restart handoff is in flight', 'restarting'],
      ['does NOT re-check (and clobber) when an update is already staged ready', 'ready'],
      ['does NOT re-check while a download is in flight', 'downloading'],
    ] as const)('%s', async (_name, phase) => {
      getUpdateState().phase = phase;
      getUpdateState().latestVersion = '2.0.0';
      await runUpdateCheck();
      expect(mockCheck).not.toHaveBeenCalled();
      expect(getUpdateState().phase).toBe(phase);
    });
  });

  describe('remote (non-loopback) sessions', () => {
    it.each([
      ['a host scope refusal', hostScopeRefused],
      ['a method_not_found refusal from an older backend', methodNotFound],
    ])('maps %s to unsupported, not the error phase', async (_label, refusal) => {
      // The updater RPCs are host-scoped, so a remote client's launch check is
      // refused. That is "not available here", not a failure — the panel must
      // show the clean unsupported copy rather than a scary error callout.
      mockCheck.mockRejectedValue(refusal());
      await runUpdateCheck();
      const s = getUpdateState();
      expect(s.supported).toBe(false);
      expect(s.phase).toBe('idle');
      expect(s.error).toBe('');
      expect(hasPendingUpdate()).toBe(false);
    });

    it('drops a previously-found update when a later check is refused', async () => {
      mockCheck.mockResolvedValue(availability({ available: true, latestVersion: '2.0.0' }));
      await runUpdateCheck();
      expect(hasPendingUpdate()).toBe(true);
      mockCheck.mockRejectedValue(methodNotFound());
      await runUpdateCheck();
      expect(getUpdateState().latestVersion).toBe('');
      expect(hasPendingUpdate()).toBe(false);
    });

    // A dead socket rejects with DisconnectedError, with no `code` at all.
    it.each([
      ['surfaces a check failure as the error phase', new Error('network boom')],
      ['keeps a genuine backend error (method_error) in the error phase',
        methodError('check for update: github: 503')],
      ['keeps a transport failure (no code) in the error phase',
        Object.assign(new Error('socket closed'), { name: 'DisconnectedError' })],
      ['keeps an RPC timeout in the error phase',
        Object.assign(new Error('RPC timed out'), { name: 'TransportError', code: 'timeout' })],
    ])('%s', async (_name, failure) => {
      mockCheck.mockRejectedValue(failure);
      await runUpdateCheck();
      const s = getUpdateState();
      expect(s.phase).toBe('error');
      expect(s.supported).toBe(true);
      expect(s.error).not.toBe('');
    });
  });

  describe('lastApplyFailure', () => {
    const notice = 'Update to 2.0.0 didn’t apply — still running 1.0.0.';

    it('surfaces the backend notice alongside a supported check', async () => {
      mockCheck.mockResolvedValue(availability({ lastApplyFailure: notice }));
      await runUpdateCheck();
      const s = getUpdateState();
      expect(s.supported).toBe(true);
      expect(s.lastApplyFailure).toBe(notice);
    });

    it('persists across re-checks and through a found update', async () => {
      // The backend recomputes it once at boot and returns it from every
      // check for the rest of the process; the store must not drop it just
      // because the phase moved on.
      mockCheck.mockResolvedValue(availability({ lastApplyFailure: notice }));
      await runUpdateCheck();
      mockCheck.mockResolvedValue(
        availability({ available: true, latestVersion: '2.0.0', lastApplyFailure: notice }),
      );
      await runUpdateCheck();
      expect(getUpdateState().phase).toBe('available');
      expect(getUpdateState().lastApplyFailure).toBe(notice);
    });

    it('disappears when a check returns without one', async () => {
      mockCheck.mockResolvedValue(availability({ lastApplyFailure: notice }));
      await runUpdateCheck();
      mockCheck.mockResolvedValue(availability());
      await runUpdateCheck();
      expect(getUpdateState().lastApplyFailure).toBe('');
    });

    it('survives a failed check rather than being erased by it', async () => {
      // A network blip says nothing about whether the previous session's
      // install applied, so the notice must outlive it.
      mockCheck.mockResolvedValue(availability({ lastApplyFailure: notice }));
      await runUpdateCheck();
      mockCheck.mockRejectedValue(new Error('network boom'));
      await runUpdateCheck();
      expect(getUpdateState().phase).toBe('error');
      expect(getUpdateState().lastApplyFailure).toBe(notice);
    });

    it('arrives even when the very first check is offline', async () => {
      // The backend reports a failed release check as checkError on the
      // result, precisely so the boot-detected notice is not lost behind it —
      // there is no earlier successful check to have latched it from.
      mockCheck.mockResolvedValue(
        availability({ lastApplyFailure: notice, checkError: 'check for update: offline' }),
      );
      await runUpdateCheck();
      expect(getUpdateState().phase).toBe('error');
      expect(getUpdateState().lastApplyFailure).toBe(notice);
    });

    it('is cleared when the session turns out not to support updates', async () => {
      mockCheck.mockResolvedValue(availability({ lastApplyFailure: notice }));
      await runUpdateCheck();
      mockCheck.mockRejectedValue(methodNotFound());
      await runUpdateCheck();
      expect(getUpdateState().lastApplyFailure).toBe('');
    });
  });

  describe('hasPendingUpdate', () => {
    it('tracks the latest check: false → true → false', async () => {
      expect(hasPendingUpdate()).toBe(false);
      mockCheck.mockResolvedValue(availability({ available: true, latestVersion: '2.0.0' }));
      await runUpdateCheck();
      expect(hasPendingUpdate()).toBe(true);
      mockCheck.mockResolvedValue(availability({ available: false }));
      await runUpdateCheck();
      expect(hasPendingUpdate()).toBe(false);
    });

    it('leaves the page’s own computer to this store, and asks the remote status where this store cannot', async () => {
      initServiceUpdates();
      mockCheck.mockResolvedValue(availability({ available: false }));
      await runUpdateCheck();
      // The desktop's own remote status offers what its local check does
      // not: the local answer stands for this computer.
      emitWailsEvent('service:update-status', {
        supervised: false, remoteUpdatable: true, available: true, currentVersion: '1.0.0',
        phase: 'idle', latestVersion: '2.0.0', latestTag: 'v2.0.0',
      });
      expect(hasPendingUpdate()).toBe(false);
      // A browser or a phone: no in-app updater, so the remote status is the answer.
      getUpdateState().supported = false;
      expect(hasPendingUpdate()).toBe(true);
    });
  });

  describe('startUpdateDownload', () => {
    it('starts the download and optimistically flips to "downloading" from "available"', async () => {
      getUpdateState().phase = 'available';
      await startUpdateDownload();
      // The latest path passes the empty tag, which the backend maps to the
      // already-staged pending release.
      expect(mockDownload).toHaveBeenCalledWith('');
      expect(getUpdateState().phase).toBe('downloading');
    });

    it('is a no-op from the error phase — the backend has reset to StateError, so retry is a re-check', async () => {
      // Regression: after a failed download the Download button must not be a
      // dead control. The store refuses to start unless phase is "available".
      getUpdateState().phase = 'error';
      getUpdateState().latestVersion = '2.0.0';
      await startUpdateDownload();
      expect(mockDownload).not.toHaveBeenCalled();
      expect(getUpdateState().phase).toBe('error');
    });

    it('flips to "error" when the download RPC rejects', async () => {
      getUpdateState().phase = 'available';
      mockDownload.mockRejectedValue(new Error('rpc fail'));
      await startUpdateDownload();
      expect(getUpdateState().phase).toBe('error');
      expect(getUpdateState().error).not.toBe('');
    });

    // The by-tag flow must work even with no pending update: a rollback while
    // already on the latest has phase "up-to-date", not "available".
    it.each([
      ['installs a specific (older) version from "up-to-date" — the rollback path', 'up-to-date'],
      ['allows a by-tag retry from the "error" phase', 'error'],
    ] as const)('%s', async (_name, phase) => {
      getUpdateState().phase = phase;
      await startUpdateDownload('v0.0.6');
      expect(mockDownload).toHaveBeenCalledWith('v0.0.6');
      expect(getUpdateState().phase).toBe('downloading');
    });

    it('refuses a by-tag install while a download is already in flight', async () => {
      getUpdateState().phase = 'downloading';
      await startUpdateDownload('v0.0.6');
      expect(mockDownload).not.toHaveBeenCalled();
    });
  });

  describe('version selection', () => {
    const versions = () => [
      release('v0.0.9', { prerelease: true }),
      release('v0.0.8', { isLatest: true, name: 'Latest' }),
      release('v0.0.7', { isCurrent: true }),
      release('v0.0.6', { isOlder: true }),
    ];

    it('loadVersions populates the list and defaults the selection to latest', async () => {
      mockList.mockResolvedValue(versions());
      await loadVersions();
      const s = getUpdateState();
      expect(s.versionsLoaded).toBe(true);
      expect(s.availableVersions).toHaveLength(4);
      expect(s.selectedTag).toBe('v0.0.8');
    });

    it('loadVersions surfaces an error and stays unloaded on failure', async () => {
      mockList.mockRejectedValue(new Error('list boom'));
      await loadVersions();
      const s = getUpdateState();
      expect(s.versionsError).not.toBe('');
      expect(s.versionsLoaded).toBe(false);
    });

    it('loadVersions leaves the selection empty when no versions are installable', async () => {
      mockList.mockResolvedValue([]);
      await loadVersions();
      const s = getUpdateState();
      expect(s.versionsLoaded).toBe(true);
      expect(s.availableVersions).toHaveLength(0);
      expect(s.selectedTag).toBe('');
    });

    it('loadVersions falls back to the newest entry when none is marked latest', async () => {
      // No stable release (all prereleases) → no isLatest → default to the
      // newest listed entry rather than leaving nothing selected.
      mockList.mockResolvedValue([
        release('v0.1.0-rc2', { prerelease: true }),
        release('v0.1.0-rc1', { prerelease: true }),
      ]);
      await loadVersions();
      expect(getUpdateState().selectedTag).toBe('v0.1.0-rc2');
    });

    it('loadVersions preserves a still-valid selection across a reload', async () => {
      mockList.mockResolvedValue(versions());
      await loadVersions();
      selectVersion('v0.0.6');
      await loadVersions(); // same list returned again
      expect(getUpdateState().selectedTag).toBe('v0.0.6');
    });

    it('selectedVersion resolves the picked summary', async () => {
      mockList.mockResolvedValue(versions());
      await loadVersions();
      selectVersion('v0.0.6');
      expect(selectedVersion()?.tag).toBe('v0.0.6');
      expect(selectedVersion()?.isOlder).toBe(true);
    });

    it('canInstallSelected allows a downgrade but refuses the current version', async () => {
      mockList.mockResolvedValue(versions());
      await loadVersions();
      getUpdateState().phase = 'up-to-date';

      selectVersion('v0.0.6'); // older — rollback allowed
      expect(canInstallSelected()).toBe(true);

      selectVersion('v0.0.7'); // the running version — reinstall is a no-op
      expect(canInstallSelected()).toBe(false);
    });

    it('canInstallSelected is false while an install is in flight', async () => {
      mockList.mockResolvedValue(versions());
      await loadVersions();
      selectVersion('v0.0.6');
      getUpdateState().phase = 'downloading';
      expect(canInstallSelected()).toBe(false);
    });
  });

  describe('recovery from the error phase', () => {
    it('completes a full re-check → available → download → ready cycle', async () => {
      // After a failed install the UI rests in "error" with the staged
      // artifact still on disk, and the only affordance is Check for updates.
      // That path must not be blocked anywhere: runUpdateCheck's overlap guard
      // deliberately does not list "error", and startUpdateDownload accepts
      // "available" whether it was reached from idle or from a failure.
      mockCheck.mockResolvedValue(availability({ available: false }));
      const cleanup = initUpdates();
      await tick(); // settle the launch check before driving the failure
      emitWailsEvent('updater:error', { stage: 'install', message: 'swap failed' });
      expect(getUpdateState().phase).toBe('error');

      mockCheck.mockResolvedValue(availability({ available: true, latestVersion: '2.0.0' }));
      await runUpdateCheck();
      expect(getUpdateState().phase).toBe('available');
      expect(getUpdateState().error).toBe('');

      await startUpdateDownload();
      expect(mockDownload).toHaveBeenCalledWith('');
      expect(getUpdateState().phase).toBe('downloading');

      emitWailsEvent('updater:ready', null);
      expect(getUpdateState().phase).toBe('ready');
      cleanup();
    });
  });

  describe('restartForUpdate', () => {
    it('restarts only when an update is staged ready', async () => {
      getUpdateState().phase = 'ready';
      await restartForUpdate();
      expect(mockRestart).toHaveBeenCalledOnce();
    });

    it('is a no-op from any non-ready phase', async () => {
      getUpdateState().phase = 'available';
      await restartForUpdate();
      expect(mockRestart).not.toHaveBeenCalled();
    });

    it('latches into "restarting" so the handoff cannot be double-fired', async () => {
      // On WSL the RPC returns once the directive reaches the Windows
      // launcher, which then spends up to two minutes verifying and swapping
      // while this process stays alive. Staying in "ready" would leave the
      // Restart button live, and a second click would be refused as busy —
      // an error surfaced for an install that is in fact proceeding.
      getUpdateState().phase = 'ready';
      await restartForUpdate();
      expect(getUpdateState().phase).toBe('restarting');
      await restartForUpdate();
      expect(mockRestart).toHaveBeenCalledOnce();
    });

    it('moves to "error" when the restart RPC rejects', async () => {
      getUpdateState().phase = 'ready';
      mockRestart.mockRejectedValue(new Error('nothing staged'));
      await restartForUpdate();
      expect(getUpdateState().phase).toBe('error');
      expect(getUpdateState().error).not.toBe('');
    });

    it('a failed handoff reported via updater:error lands in "error"', async () => {
      // The backend unwinds a handoff the launcher never acknowledged (or
      // failed) with a terminal updater:error; that event is what moves the
      // UI out of "restarting".
      mockCheck.mockResolvedValue(availability({ available: false }));
      const cleanup = initUpdates();
      await tick();
      getUpdateState().phase = 'ready';
      await restartForUpdate();
      expect(getUpdateState().phase).toBe('restarting');
      emitWailsEvent('updater:error', {
        stage: 'install',
        message: 'The Windows launcher did not respond to the install request within 10s, so the update was not applied.',
      });
      expect(getUpdateState().phase).toBe('error');
      cleanup();
    });
  });

  describe('resync across a reset', () => {
    it('drops the answer of a resync begun before the reset', async () => {
      let answerStale!: (status: { phase: string; restartPhase: string }) => void;
      setBindingMock('GetUpdaterStatus', () => new Promise((resolve) => { answerStale = resolve; }));
      const stale = resyncUpdaterAfterGap();

      expect(await resetRegistry.reset()).toEqual([]); // as between two tests
      resetToLocalPage();
      let answerFresh!: (status: { phase: string; restartPhase: string }) => void;
      setBindingMock('GetUpdaterStatus', () => new Promise((resolve) => { answerFresh = resolve; }));
      const fresh = resyncUpdaterAfterGap();
      await vi.waitFor(() => expect(answerFresh).toBeDefined());

      answerStale({ phase: 'ready', restartPhase: '' });
      await stale;
      expect(getUpdateState().phase).toBe('idle');

      answerFresh({ phase: 'verifying', restartPhase: '' });
      await fresh;
      expect(getUpdateState().phase).toBe('verifying');
    });
  });

  describe('restart waiting for running work', () => {
    const waitingFor = 'Waiting for provider turns to finish…';
    let cleanup: () => void;

    beforeEach(async () => {
      mockCheck.mockResolvedValue(availability({ available: false }));
      cleanup = initUpdates();
      await tick();
    });

    afterEach(() => {
      cleanup();
    });

    it('moves a requested restart to "waiting" with what it waits for', async () => {
      getUpdateState().phase = 'ready';
      await restartForUpdate();
      emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
      const s = getUpdateState();
      expect(s.phase).toBe('waiting');
      expect(s.waitingFor).toBe(waitingFor);
      expect(isUpdateFlowBusy(s.phase)).toBe(true);
    });

    it('follows the wait into the handoff', () => {
      emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
      emitWailsEvent('updater:restart', { phase: 'restarting' });
      expect(getUpdateState().phase).toBe('restarting');
      expect(getUpdateState().waitingFor).toBe('');
    });

    it('returns to "ready" when the wait is canceled', async () => {
      emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
      await cancelRestartForUpdate();
      expect(mockCancelRestart).toHaveBeenCalledOnce();
      expect(getUpdateState().phase).toBe('ready');
      expect(getUpdateState().waitingFor).toBe('');
      // The backend's frame for the same cancel changes nothing further.
      emitWailsEvent('updater:restart', { phase: 'canceled' });
      expect(getUpdateState().phase).toBe('ready');
    });

    it('returns to rest and checks again when a remote request cancels its download', async () => {
      mockCheck.mockClear();
      mockCheck.mockResolvedValue(availability({ available: true, latestVersion: '2.0.0' }));
      for (const step of ['updater:download-started', 'updater:verifying', 'updater:installing'] as const) {
        emitWailsEvent('updater:download-started', null);
        if (step !== 'updater:download-started') emitWailsEvent(step, null);
        expect(isDownloadInFlight(getUpdateState().phase)).toBe(true);
        // The backend abandons the download without an updater:error.
        emitWailsEvent('updater:restart', { phase: 'canceled' });
        await tick();
        const s = getUpdateState();
        expect(s.phase).toBe('available');
        expect(s.latestVersion).toBe('2.0.0');
        expect(s.error).toBe('');
      }
      expect(mockCheck).toHaveBeenCalledTimes(3);
    });

    it('a cancel from another window returns this one to "ready"', () => {
      emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
      emitWailsEvent('updater:restart', { phase: 'canceled' });
      expect(getUpdateState().phase).toBe('ready');
    });

    it('cancels only a waiting restart', async () => {
      getUpdateState().phase = 'restarting';
      await cancelRestartForUpdate();
      expect(mockCancelRestart).not.toHaveBeenCalled();
    });

    it('keeps waiting and says why when the cancel is refused', async () => {
      emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
      mockCancelRestart.mockRejectedValue(new Error('the update is already restarting'));
      await cancelRestartForUpdate();
      const s = getUpdateState();
      expect(s.phase).toBe('waiting');
      expect(s.cancelError).toBe('The update is already restarting.');
      expect(s.canceling).toBe(false);
    });

    it('lands in "error" when the handoff after the wait fails', () => {
      emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
      emitWailsEvent('updater:restart', { phase: 'failed', error: 'restart to update: the swap helper could not start' });
      const s = getUpdateState();
      expect(s.phase).toBe('error');
      expect(s.error).toBe('The swap helper could not start.');
    });

    it('leaves an abandoned handoff to updater:error', () => {
      emitWailsEvent('updater:restart', { phase: 'restarting' });
      emitWailsEvent('updater:restart', { phase: 'idle' });
      expect(getUpdateState().phase).toBe('restarting');
      emitWailsEvent('updater:error', { stage: 'install', message: 'The Windows launcher could not install the update.' });
      expect(getUpdateState().phase).toBe('error');
    });

    it('a reloaded page picks up a restart that is still waiting', async () => {
      expect(await resetRegistry.reset()).toEqual([]); // as a reload
      resetToLocalPage();
      mockCheck.mockResolvedValue(availability({ available: true, latestVersion: '2.0.0', restartWaitingFor: waitingFor }));
      cleanup = initUpdates();
      await tick();
      const s = getUpdateState();
      expect(s.phase).toBe('waiting');
      expect(s.waitingFor).toBe(waitingFor);
    });

    describe('Close terminals', () => {
      const terminalsReason = 'Close this computer’s terminals to finish the update.';
      const terminalsWait = { phase: 'waiting', waitingFor: terminalsReason, waitingKind: 'terminals' };

      it('is offered only while the restart waits for terminals alone', () => {
        emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
        expect(canCloseTerminalsForUpdate()).toBe(false);
        emitWailsEvent('updater:restart', terminalsWait);
        expect(getUpdateState().waitingKind).toBe('terminals');
        expect(canCloseTerminalsForUpdate()).toBe(true);
        // Another wait replaces the kind with its own (none).
        emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
        expect(getUpdateState().waitingKind).toBe('');
        expect(canCloseTerminalsForUpdate()).toBe(false);
        emitWailsEvent('updater:restart', terminalsWait);
        emitWailsEvent('updater:restart', { phase: 'restarting' });
        expect(getUpdateState().waitingKind).toBe('');
        expect(canCloseTerminalsForUpdate()).toBe(false);
      });

      it('is not offered to a session without the grants', async () => {
        emitWailsEvent('updater:restart', terminalsWait);
        await pairWithScopes(SCOPES.filter((scope) => scope !== 'terminal:operate'));
        expect(canCloseTerminalsForUpdate()).toBe(false);
        resetToLocalPage();
        expect(canCloseTerminalsForUpdate()).toBe(true);
      });

      it('closes them on this computer, busy until answered', async () => {
        emitWailsEvent('updater:restart', terminalsWait);
        let answer!: (closed: number) => void;
        mockCloseTerminals.mockImplementation(() => {
          expect(takePinnedBackend()).toBe(HOME_BACKEND);
          return new Promise<number>((done) => { answer = done; }) as ReturnType<typeof CloseTerminalsForUpdate>;
        });
        const closing = closeTerminalsForUpdate();
        expect(getUpdateState().closingTerminals).toBe(true);
        await closeTerminalsForUpdate();
        expect(mockCloseTerminals).toHaveBeenCalledOnce();
        answer(1);
        await closing;
        expect(getUpdateState().closingTerminals).toBe(false);
        expect(getUpdateState().closeTerminalsError).toBe('');
        emitWailsEvent('updater:restart', { phase: 'restarting' });
        expect(getUpdateState().phase).toBe('restarting');
      });

      it('keeps waiting and says why when the close is refused', async () => {
        emitWailsEvent('updater:restart', terminalsWait);
        mockCloseTerminals.mockRejectedValue(new Error('no update is waiting for this computer’s terminals to close'));
        await closeTerminalsForUpdate();
        const s = getUpdateState();
        expect(s.phase).toBe('waiting');
        expect(s.closeTerminalsError).toBe('No update is waiting for this computer’s terminals to close.');
        expect(s.closingTerminals).toBe(false);
        // The error belongs to that wait.
        emitWailsEvent('updater:restart', { phase: 'canceled' });
        expect(getUpdateState().closeTerminalsError).toBe('');
      });

      it('keeps no refusal for a later wait', async () => {
        emitWailsEvent('updater:restart', terminalsWait);
        mockCloseTerminals.mockRejectedValue(new Error('the update is not waiting for this computer’s terminals alone'));
        await closeTerminalsForUpdate();
        expect(getUpdateState().closeTerminalsError).not.toBe('');
        // The wait moves on to other work: the refusal was about the last one.
        emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
        expect(getUpdateState().closeTerminalsError).toBe('');

        // A refusal that answers after its wait ended is shown on no wait.
        emitWailsEvent('updater:restart', terminalsWait);
        let refuse!: (err: Error) => void;
        mockCloseTerminals.mockImplementation(() => new Promise<number>((_, reject) => { refuse = reject; }) as ReturnType<typeof CloseTerminalsForUpdate>);
        const closing = closeTerminalsForUpdate();
        emitWailsEvent('updater:restart', { phase: 'canceled' });
        refuse(new Error('the update is not waiting for this computer’s terminals alone'));
        await closing;
        expect(getUpdateState().closeTerminalsError).toBe('');
        getUpdateState().phase = 'ready';
        emitWailsEvent('updater:restart', terminalsWait);
        expect(getUpdateState().closeTerminalsError).toBe('');
      });

      it('sends nothing for another wait', async () => {
        emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
        await closeTerminalsForUpdate();
        expect(mockCloseTerminals).not.toHaveBeenCalled();
      });

      it('a reloaded page and a gap recovery keep the kind', async () => {
        expect(await resetRegistry.reset()).toEqual([]); // as a reload
        resetToLocalPage();
        mockCheck.mockResolvedValue(availability({ restartWaitingFor: terminalsReason, restartWaitingKind: 'terminals' }));
        cleanup = initUpdates();
        await tick();
        expect(getUpdateState().phase).toBe('waiting');
        expect(canCloseTerminalsForUpdate()).toBe(true);

        emitWailsEvent('updater:restart', { phase: 'waiting', waitingFor });
        setBindingMock('GetUpdaterStatus', async () => ({ phase: 'ready', restartPhase: 'waiting', waitingFor: terminalsReason, waitingKind: 'terminals' }));
        await resyncUpdaterAfterGap();
        expect(getUpdateState().waitingKind).toBe('terminals');
        expect(canCloseTerminalsForUpdate()).toBe(true);
      });
    });

    it('a reloaded page shows a restart that already handed off', async () => {
      expect(await resetRegistry.reset()).toEqual([]); // as a reload
      resetToLocalPage();
      mockCheck.mockResolvedValue(availability({ available: true, latestVersion: '2.0.0', restartingTo: '2.0.0' }));
      cleanup = initUpdates();
      await tick();
      const s = getUpdateState();
      expect(s.phase).toBe('restarting');
      expect(s.latestVersion).toBe('2.0.0');
      await restartForUpdate();
      expect(mockRestart).not.toHaveBeenCalled();
    });
  });

  describe('initUpdates event bridge', () => {
    let cleanup: () => void;

    beforeEach(async () => {
      // The launch check fires inside initUpdates; settle it to up-to-date so
      // each event assertion starts from a known phase.
      mockCheck.mockResolvedValue(availability({ available: false }));
      cleanup = initUpdates();
      await tick();
    });

    afterEach(() => {
      cleanup();
    });

    it('subscribes to all six updater channels', () => {
      for (const ch of [
        'updater:download-started',
        'updater:progress',
        'updater:verifying',
        'updater:installing',
        'updater:ready',
        'updater:restart',
        'updater:error',
      ]) {
        expect(wailsListenerCount(ch)).toBe(1);
      }
    });

    it('maps progress events to the downloading phase with byte counts', () => {
      emitWailsEvent('updater:progress', { written: 512, total: 2048 });
      const s = getUpdateState();
      expect(s.phase).toBe('downloading');
      expect(s.written).toBe(512);
      expect(s.total).toBe(2048);
    });

    it('advances through verifying → installing → ready', () => {
      emitWailsEvent('updater:verifying', null);
      expect(getUpdateState().phase).toBe('verifying');
      emitWailsEvent('updater:installing', null);
      expect(getUpdateState().phase).toBe('installing');
      emitWailsEvent('updater:ready', null);
      expect(getUpdateState().phase).toBe('ready');
    });

    // The rollback path emits stage "check" when a chosen tag can't be
    // resolved; the store renders it the same way as any other stage.
    it.each([
      ['formats an error event with its stage and message', 'verify', 'digest mismatch',
        'Update verify failed: digest mismatch'],
      ['formats a by-tag resolve failure (stage "check") emitted by the backend goroutine', 'check',
        'release v9.9.9 is not installable on this platform',
        'Update check failed: release v9.9.9 is not installable on this platform'],
    ])('%s', (_name, stage, message, formatted) => {
      emitWailsEvent('updater:error', { stage, message });
      const s = getUpdateState();
      expect(s.phase).toBe('error');
      expect(s.error).toBe(formatted);
    });

    it('cleanup unsubscribes every channel', () => {
      cleanup();
      expect(wailsListenerCount('updater:progress')).toBe(0);
      expect(wailsListenerCount('updater:ready')).toBe(0);
      cleanup = initUpdates(); // re-arm so afterEach stays balanced
    });

    it('is idempotent — a second initUpdates does not double-subscribe', () => {
      const secondCleanup = initUpdates();
      expect(wailsListenerCount('updater:progress')).toBe(1);
      secondCleanup(); // no-op cleanup; the real subscription stays live
      expect(wailsListenerCount('updater:progress')).toBe(1);
    });
  });

  // The repeating check initUpdates starts. It runs on a timer nobody
  // pressed, so it must not flash the Updates page or raise an error for a
  // release source it cannot reach.
  describe('background check', () => {
    let cleanup: () => void;

    // start runs initUpdates and settles the launch check on `launch`.
    async function start(launch: Partial<Availability> = {}): Promise<void> {
      mockCheck.mockResolvedValueOnce(availability(launch));
      cleanup = initUpdates();
      await vi.advanceTimersByTimeAsync(0);
      mockCheck.mockClear();
    }

    const interval = () => vi.advanceTimersByTimeAsync(UPDATE_CHECK_INTERVAL_MS);

    // pendingCheck leaves the next CheckForUpdate unanswered until settled.
    function pendingCheck() {
      const reply = deferred<Availability>();
      mockCheck.mockReturnValueOnce(reply.promise as ReturnType<typeof CheckForUpdate>);
      return reply;
    }

    beforeEach(() => {
      vi.useFakeTimers();
      cleanup = () => {};
    });

    afterEach(() => {
      cleanup();
      vi.useRealTimers();
    });

    it('asks again every interval while the page is open', async () => {
      await start();
      mockCheck.mockResolvedValue(availability());
      await vi.advanceTimersByTimeAsync(UPDATE_CHECK_INTERVAL_MS - 1);
      expect(mockCheck).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(1);
      expect(mockCheck).toHaveBeenCalledTimes(1);
      await interval();
      expect(mockCheck).toHaveBeenCalledTimes(2);
    });

    it('stops with the cleanup, and a second init starts one timer', async () => {
      await start();
      mockCheck.mockResolvedValue(availability());
      cleanup();
      await interval();
      expect(mockCheck).not.toHaveBeenCalled();

      await start();
      mockCheck.mockResolvedValue(availability());
      initUpdates();
      await interval();
      expect(mockCheck).toHaveBeenCalledTimes(1);
    });

    it('finds a release published after launch without showing "checking"', async () => {
      await start();
      expect(hasPendingUpdate()).toBe(false);
      const reply = pendingCheck();
      await interval();
      expect(mockCheck).toHaveBeenCalledTimes(1);
      expect(getUpdateState().phase).toBe('up-to-date');

      reply.resolve(availability({ available: true, latestVersion: '2.0.0', releaseNotes: 'n' }));
      await vi.advanceTimersByTimeAsync(0);
      const s = getUpdateState();
      expect(s.phase).toBe('available');
      expect(s.latestVersion).toBe('2.0.0');
      expect(s.releaseNotes).toBe('n');
      expect(hasPendingUpdate()).toBe(true);
    });

    it('moves an offered release on to a newer one', async () => {
      await start({ available: true, latestVersion: '2.0.0' });
      mockCheck.mockResolvedValue(availability({ available: true, latestVersion: '3.0.0' }));
      await interval();
      expect(getUpdateState().phase).toBe('available');
      expect(getUpdateState().latestVersion).toBe('3.0.0');
    });

    it('says nothing when the release source cannot be reached', async () => {
      await start();
      mockCheck.mockResolvedValue(availability({ checkError: 'check for update: offline' }));
      await interval();
      const s = getUpdateState();
      expect(s.phase).toBe('up-to-date');
      expect(s.error).toBe('');
    });

    it('still copies the boot notice from a check that failed', async () => {
      await start();
      mockCheck.mockResolvedValue(
        availability({ checkError: 'check for update: offline', lastApplyFailure: 'did not apply' }),
      );
      await interval();
      expect(getUpdateState().lastApplyFailure).toBe('did not apply');
    });

    it('reports a failed check that took an offered download away', async () => {
      // The backend drops its resolved release when a check fails, so the
      // Download button the page showed could no longer run.
      await start({ available: true, latestVersion: '2.0.0' });
      mockCheck.mockResolvedValue(availability({ checkError: 'check for update: offline' }));
      await interval();
      const s = getUpdateState();
      expect(s.phase).toBe('error');
      expect(s.error).not.toBe('');
      expect(hasPendingUpdate()).toBe(true);
    });

    it('keeps an offered download when the call never reached the backend', async () => {
      await start({ available: true, latestVersion: '2.0.0' });
      mockCheck.mockRejectedValue(new DisconnectedError());
      await interval();
      expect(getUpdateState().phase).toBe('available');
      expect(getUpdateState().error).toBe('');
    });

    it('reports a failure that is neither the release source nor the connection', async () => {
      await start();
      mockCheck.mockRejectedValue(methodError('check for update: panic'));
      await interval();
      expect(getUpdateState().phase).toBe('error');
      expect(getUpdateState().error).not.toBe('');
    });

    it('recovers from a launch check that failed', async () => {
      await start({ checkError: 'check for update: offline' });
      expect(getUpdateState().phase).toBe('error');

      // Still offline: the launch error stays as it was.
      mockCheck.mockResolvedValueOnce(availability({ checkError: 'check for update: offline' }));
      await interval();
      expect(getUpdateState().phase).toBe('error');

      mockCheck.mockResolvedValueOnce(availability({ available: true, latestVersion: '2.0.0' }));
      await interval();
      const s = getUpdateState();
      expect(s.phase).toBe('available');
      expect(s.error).toBe('');
    });

    it.each([
      ['a failed download', () => emitWailsEvent('updater:error', { stage: 'verify', message: 'digest mismatch' })],
      ['a failed restart', () => emitWailsEvent('updater:restart', { phase: 'failed', error: 'no helper' })],
    ])('leaves the error of %s for the user', async (_label, failFlow) => {
      await start({ available: true, latestVersion: '2.0.0' });
      failFlow();
      const shown = getUpdateState().error;
      mockCheck.mockResolvedValue(availability({ available: true, latestVersion: '2.0.0' }));
      await interval();
      expect(mockCheck).not.toHaveBeenCalled();
      expect(getUpdateState().phase).toBe('error');
      expect(getUpdateState().error).toBe(shown);
    });

    it('a manual check after a failed download lets background checks resume', async () => {
      await start({ available: true, latestVersion: '2.0.0' });
      emitWailsEvent('updater:error', { stage: 'verify', message: 'digest mismatch' });
      mockCheck.mockResolvedValue(availability({ checkError: 'check for update: offline' }));
      await runUpdateCheck();
      expect(getUpdateState().phase).toBe('error');
      mockCheck.mockClear();

      mockCheck.mockResolvedValue(availability({ available: true, latestVersion: '2.0.0' }));
      await interval();
      expect(mockCheck).toHaveBeenCalledTimes(1);
      expect(getUpdateState().phase).toBe('available');
    });

    it('does not run while an update is staged ready', async () => {
      await start({ available: true, latestVersion: '2.0.0' });
      emitWailsEvent('updater:ready', null);
      await interval();
      expect(mockCheck).not.toHaveBeenCalled();
      expect(getUpdateState().phase).toBe('ready');
    });

    it('drops its answer when an install by tag started while it was asking', async () => {
      await start({ available: true, latestVersion: '2.0.0' });
      const reply = pendingCheck();
      await interval();
      await startUpdateDownload('v1.5.0');
      expect(getUpdateState().phase).toBe('downloading');

      reply.resolve(availability({ available: true, latestVersion: '2.0.0' }));
      await vi.advanceTimersByTimeAsync(0);
      expect(getUpdateState().phase).toBe('downloading');
    });

    // The backend runs a download after the check in flight, on the release
    // that check resolves, so Download waits for the answer the page will show.
    it('holds Download until its answer is in, then downloads what the page shows', async () => {
      await start({ available: true, latestVersion: '2.0.0' });
      const reply = pendingCheck();
      await interval();

      const first = startUpdateDownload();
      const second = startUpdateDownload();
      await vi.advanceTimersByTimeAsync(0);
      expect(mockDownload).not.toHaveBeenCalled();
      expect(getUpdateState().phase).toBe('available');

      reply.resolve(availability({ available: true, latestVersion: '3.0.0' }));
      await Promise.all([first, second]);
      expect(mockDownload).toHaveBeenCalledTimes(1);
      expect(getUpdateState().phase).toBe('downloading');
      expect(getUpdateState().latestVersion).toBe('3.0.0');
    });

    it('does not download when the check it waited for took the offer away', async () => {
      await start({ available: true, latestVersion: '2.0.0' });
      const reply = pendingCheck();
      await interval();

      const download = startUpdateDownload();
      reply.resolve(availability({ checkError: 'check for update: offline' }));
      await download;
      expect(mockDownload).not.toHaveBeenCalled();
      expect(getUpdateState().phase).toBe('error');
      expect(getUpdateState().error).not.toBe('');
    });

    it('drops its answer when a manual check answered first', async () => {
      // The manual check ends in the phase the background one started in, so
      // only their order tells the older answer apart.
      await start({ available: true, latestVersion: '2.0.0' });
      const background = pendingCheck();
      await interval();

      mockCheck.mockResolvedValueOnce(availability({ available: true, latestVersion: '3.0.0' }));
      await runUpdateCheck();
      expect(getUpdateState().latestVersion).toBe('3.0.0');

      background.resolve(availability({ available: true, latestVersion: '2.0.0' }));
      await vi.advanceTimersByTimeAsync(0);
      expect(getUpdateState().phase).toBe('available');
      expect(getUpdateState().latestVersion).toBe('3.0.0');
    });
  });
});
