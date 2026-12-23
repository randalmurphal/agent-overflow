import { setClientLease } from '../transport/lease';
import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { apkCandidateFrom, createApkUpdater, isPublishedRelease, pickApkOffer, startApkUpdate, type ApkCandidate } from './apkUpdate';
import type { ApkFlowState, ApkUpdatePlugin, ApkUpdateState } from './plugins';
import type { TransportHello } from '../transport/wsClient';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import {
  allowApkInstalls,
  apkBuildAdvertised,
  apkOffer,
  apkOfferLabel,
  apkUpdateError,
  apkUpdatePhase,
  apkUpdateProgress,
  cancelApkUpdate,
  confirmApkUpdate,
  installApkUpdate,
  installedApk,
  mainApkCheck,
  checkMainApk,
} from '../stores/apkUpdate.svelte';

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

function hello(overrides: Partial<TransportHello> = {}): TransportHello {
  return {
    protocolVersion: PROTOCOL_VERSION, capabilities: [], backendId: 'id', backendName: 'Desk', serverTimeMs: 0, clockSkewMs: 0,
    bundleId: 'b'.repeat(64), bundleVersion: '1.5.0', minShellBuild: 10, shellBuild: 19,
    ...overrides,
  };
}

function candidate(overrides: Partial<ApkCandidate> = {}): ApkCandidate {
  return { backend: 'b-laptop', backendName: 'Laptop', bundleId: 'x', bundleVersion: '1.5.0', shellBuild: 19, ...overrides };
}

describe('the offer rule', () => {
  it('accepts only a published X.Y.Z release', () => {
    expect(isPublishedRelease('1.5.0')).toBe(true);
    for (const version of ['', 'dev', '1.5', '1.5.0-dev.1765000000', '1.5.0+meta', 'v1.5.0', '01.5.0', '1.5.0/../x', '1234567890.0.0']) {
      expect(isPublishedRelease(version), version).toBe(false);
    }
  });

  it('reads a candidate only from a hello that names a bundle, a build and a release', () => {
    expect(apkCandidateFrom(HOME_BACKEND, hello())).toEqual({
      backend: HOME_BACKEND, backendName: 'Desk', bundleId: 'b'.repeat(64), bundleVersion: '1.5.0', shellBuild: 19,
    });
    expect(apkCandidateFrom(HOME_BACKEND, null)).toBeNull();
    expect(apkCandidateFrom(HOME_BACKEND, hello({ shellBuild: 0 }))).toBeNull();
    expect(apkCandidateFrom(HOME_BACKEND, hello({ bundleId: '' }))).toBeNull();
    expect(apkCandidateFrom(HOME_BACKEND, hello({ bundleVersion: '1.6.0-dev.1765000000' }))).toBeNull();
  });

  it('offers only a strictly newer build, and never for an unknown installed build', () => {
    expect(pickApkOffer([candidate()], 18)).toEqual({ version: '1.5.0', shellBuild: 19, backendName: 'Laptop' });
    expect(pickApkOffer([candidate()], 19)).toBeNull();
    expect(pickApkOffer([candidate()], 20)).toBeNull();
    expect(pickApkOffer([candidate()], 0)).toBeNull();
  });

  it('picks the newest qualifying release, home breaking ties, as bundle sources are picked', () => {
    const older = candidate({ backend: 'b-old', bundleVersion: '1.4.0', shellBuild: 19 });
    const newer = candidate({ backend: 'b-new', backendName: 'Studio', bundleVersion: '1.6.0', shellBuild: 20 });
    const stale = candidate({ backend: 'b-stale', bundleVersion: '1.9.0', shellBuild: 18 });
    expect(pickApkOffer([older, newer, stale], 18)?.version).toBe('1.6.0');
    const home = candidate({ backend: HOME_BACKEND, backendName: 'Home', bundleVersion: '1.6.0', shellBuild: 20 });
    expect(pickApkOffer([newer, home], 18)?.backendName).toBe('Home');
    expect(pickApkOffer([home, newer], 18)?.backendName).toBe('Home');
  });
});

const IDLE: ApkFlowState = { phase: 'idle', version: '', written: 0, total: 0, outcome: '', message: '' };

class FakePlugin implements ApkUpdatePlugin {
  state_: ApkUpdateState = { versionCode: 18, versionName: '1.4.0', canRequestInstalls: true, ...IDLE };
  listener: ((event: ApkFlowState) => void) | null = null;
  removed = 0;
  mainBuild = vi.fn(async () => ({ versionCode: 348 }));
  prepare = vi.fn(async (_target: { version: string; versionCode: number }) => {});
  install = vi.fn(async (_options: { version: string }) => {});
  cancel = vi.fn(async () => ({ cancelled: true }));
  confirmInstall = vi.fn(async () => {});
  openInstallSettings = vi.fn(async () => ({ canRequestInstalls: true }));
  async state(): Promise<ApkUpdateState> {
    return { ...this.state_ };
  }
  addListener(_event: 'state', handler: (event: ApkFlowState) => void): Promise<{ remove: () => Promise<void> }> {
    this.listener = handler;
    return Promise.resolve({ remove: async () => { this.removed++; } });
  }
  /** The native flow changed: update what state() answers and send the event. */
  emit(flow: Partial<ApkFlowState>): void {
    const event = { ...IDLE, ...flow };
    this.state_ = { ...this.state_, ...event, outcome: '', message: '' };
    this.listener!(event);
  }
}

function setup(plugin: FakePlugin | null = new FakePlugin()) {
  let listener: ((backend: BackendKey, hello: TransportHello | null | undefined) => void) | null = null;
  const unsubscribe = vi.fn(() => { listener = null; });
  const updater = createApkUpdater({
    plugin: async () => plugin,
    onHello: (next) => { listener = next; return unsubscribe; },
  });
  return { updater, plugin: plugin!, unsubscribe, hello: (backend: BackendKey, next: TransportHello | null) => listener!(backend, next) };
}

const settle = async () => {
  for (let i = 0; i < 5; i++) await Promise.resolve();
};

describe('the APK updater', () => {
  let stopping: (() => void) | null = null;
  afterEach(() => {
    stopping?.();
    stopping = null;
  });

  it('publishes the installed build, the offer, and whether any computer advertised a build', async () => {
    const { updater, hello: send } = setup();
    stopping = await updater.start();
    expect(installedApk()).toEqual({ versionCode: 18, versionName: '1.4.0' });
    expect(apkOffer()).toBeNull();
    expect(apkBuildAdvertised()).toBe(false);
    send('b-laptop', hello({ backendName: 'Laptop' }));
    expect(apkOffer()).toEqual({ version: '1.5.0', shellBuild: 19, backendName: 'Laptop' });
    expect(apkBuildAdvertised()).toBe(true);
    // The same build as installed: up to date, and known to be.
    send('b-laptop', hello({ shellBuild: 18 }));
    expect(apkOffer()).toBeNull();
    expect(apkBuildAdvertised()).toBe(true);
    send('b-laptop', null);
    expect(apkBuildAdvertised()).toBe(false);
  });

  it('only offers stable releases on an older plugin', async () => {
    const { updater, hello: send } = setup();
    stopping = await updater.start();
    send(HOME_BACKEND, hello({ bundleVersion: '1.6.0-dev.1765000000', shellBuild: 25 }));
    expect(apkOffer()).toBeNull();
    expect(apkBuildAdvertised()).toBe(false);
  });

  const dev = hello({ bundleVersion: '1.6.0-dev.1765000000' });

  it('prepares main once across reconnects and waits for a tap before asking permission', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.state_.canPrepare = true;
    stopping = await updater.start();
    send(HOME_BACKEND, { ...dev, shellBuild: 0 });
    expect(plugin.mainBuild).not.toHaveBeenCalled();
    send(HOME_BACKEND, dev);
    send('b-stable', hello());
    await settle();
    send(HOME_BACKEND, null);
    send(HOME_BACKEND, dev);
    await settle();
    expect(plugin.mainBuild).toHaveBeenCalledOnce();
    const target = { version: 'main.348', versionCode: 348 };
    expect(plugin.prepare).toHaveBeenCalledExactlyOnceWith(target);
    expect(apkOfferLabel()).toBe('Android build 348');
    expect(apkOffer()?.ready).toBe(true);
    expect(plugin.install).not.toHaveBeenCalled();
    expect(plugin.openInstallSettings).not.toHaveBeenCalled();
    plugin.install.mockRejectedValueOnce(Object.assign(new Error('permission'), { code: 'permission-needed' }));
    installApkUpdate();
    await settle();
    send('b-stable', hello({ shellBuild: 10018 }));
    expect(apkOffer()?.shellBuild).toBe(10018);
    allowApkInstalls();
    await settle();
    expect(plugin.install).toHaveBeenLastCalledWith(target);
  });

  it('keeps a prepared APK through lookup failures and retries on a later resume', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.state_.canPrepare = true;
    const now = vi.spyOn(Date, 'now').mockReturnValue(10000);
    try {
      stopping = await updater.start();
      send(HOME_BACKEND, dev);
      await settle();
      plugin.mainBuild.mockRejectedValueOnce(new Error('offline'));
      await checkMainApk();
      expect(mainApkCheck()).toBe('unavailable');
      expect(apkOffer()?.ready).toBe(true);
      setClientLease('background');
      setClientLease('active');
      expect(plugin.mainBuild).toHaveBeenCalledTimes(2);
      now.mockReturnValue(310001);
      plugin.mainBuild.mockResolvedValueOnce({ versionCode: 349 });
      setClientLease('background');
      setClientLease('active');
      await settle();
      expect(apkOffer()?.shellBuild).toBe(349);
      expect(apkOffer()?.ready).toBe(true);
    } finally {
      now.mockRestore();
    }
  });

  it('retries a failed background download on resume, but respects cancellation', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.state_.canPrepare = true;
    plugin.prepare.mockRejectedValueOnce(new Error('offline'))
      .mockRejectedValueOnce(Object.assign(new Error('cancelled'), { code: 'cancelled' }));
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    await settle();
    expect(apkUpdatePhase()).toBe('idle');
    expect(apkOffer()?.shellBuild).toBe(19);
    send(HOME_BACKEND, hello());
    await settle();
    expect(plugin.prepare).toHaveBeenCalledOnce();
    setClientLease('background');
    setClientLease('active');
    await settle();
    expect(plugin.prepare).toHaveBeenCalledTimes(2);
    setClientLease('background');
    setClientLease('active');
    await settle();
    expect(plugin.prepare).toHaveBeenCalledTimes(2);
    expect(apkUpdatePhase()).toBe('idle');
    installApkUpdate();
    expect(plugin.install).toHaveBeenCalledExactlyOnceWith({ version: '1.5.0', versionCode: 19 });
  });

  it('keeps stable-only phones off main and orders releases by native build', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.state_.canPrepare = true;
    stopping = await updater.start();
    send(HOME_BACKEND, hello({ bundleVersion: '1.9.0' }));
    send('b-new', hello({ shellBuild: 10018 }));
    await settle();
    expect(plugin.mainBuild).not.toHaveBeenCalled();
    expect(plugin.prepare).toHaveBeenCalledExactlyOnceWith({ version: '1.5.0', versionCode: 10018 });
    send(HOME_BACKEND, dev);
    await settle();
    expect(apkOffer()?.shellBuild).toBe(10018);
    expect(plugin.prepare).toHaveBeenCalledOnce();
  });

  it('ignores late lookups after disconnect and never downgrades a newer phone', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.state_.canPrepare = true;
    plugin.state_.versionCode = 350;
    plugin.mainBuild.mockResolvedValueOnce({ versionCode: 370 });
    stopping = await updater.start();
    send(HOME_BACKEND, dev);
    send(HOME_BACKEND, null);
    await settle();
    expect(mainApkCheck()).toBe('off');
    expect(apkOffer()).toBeNull();
    send(HOME_BACKEND, dev);
    await checkMainApk();
    await settle();
    expect(apkOffer()).toBeNull();
    expect(plugin.prepare).not.toHaveBeenCalled();
  });

  it('shows a one-time main install for a development peer on a pre-updater APK', async () => {
    const { updater, hello: send } = setup(null);
    stopping = await updater.start();
    send(HOME_BACKEND, dev);
    expect(mainApkCheck()).toBe('manual');
    send(HOME_BACKEND, null);
    expect(mainApkCheck()).toBe('off');
  });

  it('does nothing without the native plugin (an APK built before in-app updates)', async () => {
    const { updater } = setup(null);
    stopping = await updater.start();
    expect(installedApk()).toBeNull();
    installApkUpdate();
    expect(apkUpdatePhase()).toBe('idle');
  });

  it('downloads on a tap with progress, then installs', async () => {
    const { updater, plugin, hello: send } = setup();
    const done = deferred<void>();
    plugin.install.mockImplementation(() => done.promise);
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    expect(plugin.install).toHaveBeenCalledExactlyOnceWith({ version: '1.5.0' });
    expect(apkUpdatePhase()).toBe('downloading');
    plugin.emit({ phase: 'downloading', version: '1.5.0', written: 512, total: 2048 });
    expect(apkUpdateProgress()).toEqual({ written: 512, total: 2048 });
    plugin.emit({ phase: 'downloading', version: '1.5.0', written: 1024, total: -1 });
    expect(apkUpdateProgress()).toEqual({ written: 1024, total: 0 });
    // A second tap while downloading starts nothing.
    installApkUpdate();
    expect(plugin.install).toHaveBeenCalledOnce();
    plugin.emit({ phase: 'installing', version: '1.5.0' });
    done.resolve();
    await settle();
    expect(apkUpdatePhase()).toBe('installing');
    expect(apkUpdateProgress()).toEqual({ written: 0, total: 0 });
  });

  it('starts nothing without an offer', async () => {
    const { updater, plugin } = setup();
    stopping = await updater.start();
    installApkUpdate();
    expect(plugin.install).not.toHaveBeenCalled();
  });

  it('returns to idle on cancel', async () => {
    const { updater, plugin, hello: send } = setup();
    const done = deferred<void>();
    plugin.install.mockImplementation(() => done.promise);
    plugin.cancel.mockImplementation(async () => {
      plugin.emit({ phase: 'idle', version: '1.5.0', outcome: 'canceled' });
      done.reject(Object.assign(new Error('The update download was cancelled.'), { code: 'cancelled' }));
      return { cancelled: true };
    });
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    cancelApkUpdate();
    await vi.waitFor(() => expect(apkUpdatePhase()).toBe('idle'));
    expect(plugin.cancel).toHaveBeenCalledOnce();
    expect(apkUpdateError()).toBe('');
  });

  it('asks for the install permission, then continues with the release it asked for', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.install.mockRejectedValueOnce(Object.assign(new Error('Allow Agent Overflow to install apps first.'), { code: 'permission-needed' }));
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    await vi.waitFor(() => expect(apkUpdatePhase()).toBe('permission-needed'));
    plugin.openInstallSettings.mockResolvedValueOnce({ canRequestInstalls: false });
    allowApkInstalls();
    await vi.waitFor(() => expect(plugin.openInstallSettings).toHaveBeenCalledOnce());
    await settle();
    expect(apkUpdatePhase()).toBe('permission-needed');
    expect(plugin.install).toHaveBeenCalledOnce();
    // The offer moves while Settings is open; the person asked for 1.5.0.
    const settings = deferred<{ canRequestInstalls: boolean }>();
    plugin.openInstallSettings.mockImplementationOnce(() => settings.promise);
    allowApkInstalls();
    send(HOME_BACKEND, hello({ bundleVersion: '1.6.0', shellBuild: 20 }));
    settings.resolve({ canRequestInstalls: true });
    await vi.waitFor(() => expect(plugin.install).toHaveBeenCalledTimes(2));
    expect(plugin.install).toHaveBeenLastCalledWith({ version: '1.5.0' });
  });

  it('shows a download failure in the download’s own words', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.install.mockImplementationOnce(async () => {
      plugin.emit({ phase: 'idle', version: '1.5.0', outcome: 'failed', message: 'No Android APK was published for version 1.5.0.' });
      throw new Error('No Android APK was published for version 1.5.0.');
    });
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    await vi.waitFor(() => expect(apkUpdatePhase()).toBe('error'));
    expect(apkUpdateError()).toBe('No Android APK was published for version 1.5.0.');
    // The offer stays, so the person can try again.
    expect(apkOffer()?.version).toBe('1.5.0');
  });

  it('shows a refusal that never started a download', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.install.mockRejectedValueOnce(Object.assign(new Error('Open Agent Overflow to update it.'), { code: 'not-foreground' }));
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    await vi.waitFor(() => expect(apkUpdatePhase()).toBe('error'));
    expect(apkUpdateError()).toBe('Open Agent Overflow to update it.');
  });

  it('clears an error once the offer it was about is gone', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.install.mockRejectedValueOnce(new Error('GitHub answered HTTP 503 for the Android APK of version 1.5.0.'));
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    await vi.waitFor(() => expect(apkUpdatePhase()).toBe('error'));
    send(HOME_BACKEND, null);
    expect(apkUpdatePhase()).toBe('idle');
    expect(apkUpdateError()).toBe('');
  });

  it('shows Android’s installer failure verbatim, even when it overtakes the install answer', async () => {
    const { updater, plugin, hello: send } = setup();
    const done = deferred<void>();
    plugin.install.mockImplementation(() => done.promise);
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    plugin.emit({ phase: 'idle', version: '1.5.0', outcome: 'failed', message: 'INSTALL_FAILED_UPDATE_INCOMPATIBLE: signatures do not match' });
    done.resolve();
    await settle();
    expect(apkUpdatePhase()).toBe('error');
    expect(apkUpdateError()).toBe('INSTALL_FAILED_UPDATE_INCOMPATIBLE: signatures do not match');
  });

  it('offers Confirm and Cancel while Android waits on the person', async () => {
    const { updater, plugin, hello: send } = setup();
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    plugin.emit({ phase: 'confirm', version: '1.5.0' });
    await settle();
    expect(apkUpdatePhase()).toBe('confirm');
    confirmApkUpdate();
    await settle();
    expect(plugin.confirmInstall).toHaveBeenCalledOnce();
    expect(apkUpdatePhase()).toBe('confirm');
    plugin.cancel.mockImplementationOnce(async () => {
      plugin.emit({ phase: 'idle', version: '1.5.0', outcome: 'canceled' });
      return { cancelled: true };
    });
    cancelApkUpdate();
    await vi.waitFor(() => expect(apkUpdatePhase()).toBe('idle'));
    expect(plugin.cancel).toHaveBeenCalledOnce();
  });

  it('declining Android’s confirmation returns to idle, not an error', async () => {
    const { updater, plugin, hello: send } = setup();
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    plugin.emit({ phase: 'confirm', version: '1.5.0' });
    plugin.emit({ phase: 'idle', version: '1.5.0', outcome: 'canceled' });
    expect(apkUpdatePhase()).toBe('idle');
    expect(apkUpdateError()).toBe('');
  });

  it('reconciles a confirmation that is no longer waiting', async () => {
    const plugin = new FakePlugin();
    plugin.state_.phase = 'confirm';
    const { updater } = setup(plugin);
    stopping = await updater.start();
    expect(apkUpdatePhase()).toBe('confirm');
    // The person left Android's screen with Home and the session went away.
    plugin.state_ = { ...plugin.state_, ...IDLE };
    plugin.confirmInstall.mockRejectedValueOnce(Object.assign(new Error('No update is waiting for confirmation.'), { code: 'not-waiting' }));
    confirmApkUpdate();
    await vi.waitFor(() => expect(apkUpdatePhase()).toBe('idle'));
    expect(apkUpdateError()).toBe('');
  });

  it('after a page reload, Cancel reconciles with a download that already ended', async () => {
    const plugin = new FakePlugin();
    plugin.state_ = { ...plugin.state_, phase: 'downloading', version: '1.5.0', written: 10, total: 20 };
    const { updater } = setup(plugin);
    stopping = await updater.start();
    expect(apkUpdatePhase()).toBe('downloading');
    expect(apkUpdateProgress()).toEqual({ written: 10, total: 20 });
    // The download ended while the page reloaded; its terminal event was lost.
    plugin.state_ = { ...plugin.state_, ...IDLE };
    plugin.cancel.mockResolvedValueOnce({ cancelled: false });
    cancelApkUpdate();
    await vi.waitFor(() => expect(apkUpdatePhase()).toBe('idle'));
  });

  it('after a page reload, a download failure still reaches the card', async () => {
    const plugin = new FakePlugin();
    plugin.state_ = { ...plugin.state_, phase: 'downloading', version: '1.5.0', written: 10, total: 20 };
    const { updater } = setup(plugin);
    stopping = await updater.start();
    plugin.emit({ phase: 'idle', version: '1.5.0', outcome: 'failed', message: 'The update could not be downloaded: timeout' });
    expect(apkUpdatePhase()).toBe('error');
    expect(apkUpdateError()).toBe('The update could not be downloaded: timeout');
  });

  it('an idle reading leaves a permission prompt or an error as it is', async () => {
    const { updater, plugin, hello: send } = setup();
    plugin.install.mockRejectedValueOnce(Object.assign(new Error('Allow first.'), { code: 'permission-needed' }));
    stopping = await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    await vi.waitFor(() => expect(apkUpdatePhase()).toBe('permission-needed'));
    plugin.emit({ phase: 'idle' });
    expect(apkUpdatePhase()).toBe('permission-needed');
  });

  it('stop clears what it published and detaches, and a stale answer is ignored', async () => {
    const { updater, plugin, hello: send, unsubscribe } = setup();
    const done = deferred<void>();
    plugin.install.mockImplementation(() => done.promise);
    await updater.start();
    send(HOME_BACKEND, hello());
    installApkUpdate();
    updater.stop();
    expect(installedApk()).toBeNull();
    expect(apkOffer()).toBeNull();
    expect(apkUpdatePhase()).toBe('idle');
    expect(unsubscribe).toHaveBeenCalledOnce();
    await vi.waitFor(() => expect(plugin.removed).toBe(1));
    done.reject(new Error('late'));
    await settle();
    expect(apkUpdatePhase()).toBe('idle');
    // A restart attaches afresh.
    stopping = await updater.start();
    expect(installedApk()).toEqual({ versionCode: 18, versionName: '1.4.0' });
  });

  it('is inert off the native shell', async () => {
    const stop = await startApkUpdate();
    stop();
    expect(installedApk()).toBeNull();
  });
});
