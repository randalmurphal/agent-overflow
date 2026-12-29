import { errString } from './lib/utils/errors';
import { mount, unmount } from 'svelte';
import App from './App.svelte';
import BrowserLockScreen from './lib/components/shared/BrowserLockScreen.svelte';
import LockScreen from './lib/components/shared/LockScreen.svelte';
import { installBrowserLock } from './lib/stores/browserLock.svelte';
import { setNativeAppLocked } from './lib/stores/screenPresence';
import { createLockSurface } from './lib/utils/lockSurface';
import { appTitleForEnv } from './appTitle';
import { installBrowserHistoryGuard } from './lib/utils/browserHistoryGuard';
import { installIOSInputZoomGuard } from './lib/utils/iosInputZoom';
import { installFrontendErrorCapture } from './lib/utils/frontendErrorCapture';
import { frontendErrorLog } from './lib/stores/frontendErrorLog';
import { installStaleBundleReload } from './lib/utils/staleBundleReload';
import { installPanXFade } from './lib/utils/panXFade';
import { installStepUpProof } from './lib/transport/stepUp';
import { installVersionMismatchWording } from './lib/stores/versionMismatch';
import { installConnectionErrorNaming } from './lib/stores/attachedBackends.svelte';
import { wireAppStores } from './lib/stores/wireAppStores';
import { isFrontendOnly } from './lib/transport/runMode';
import { admitPairingLink } from './lib/transport/buildVariant';
import { HOME_BACKEND, attachedBackends, backendById, syncAttachedBackends } from './lib/transport/backends';
import { pairingBackendKey } from './lib/transport/backendAttach';
import { parsePairingFragment, type PairingPayload } from './lib/transport/deviceSession';
import { wsClient } from './lib/transport/wsClient';
import { initializeSelectedBackend, setSelectedBackend } from './lib/stores/selectedBackend.svelte';
import { loadSystems } from './lib/stores/systems.svelte';
import {
  adoptPairingEndpoint,
  installNativeShell,
  prepareNativeShell,
} from './lib/native/boot';
import type { MemoryReport } from './lib/stores/memoryReport';
import {
  revealDrainStats,
  type RevealDrainSummary,
} from './lib/stores/revealDrainProbe';
import { pendingItemEventsSettled } from './lib/stores/itemEventSettlement';

import './fonts';
import './app.css';

document.title = appTitleForEnv(import.meta.env);

// Install before mount so mount-time exceptions are captured too.
installFrontendErrorCapture(frontendErrorLog);
installBrowserHistoryGuard();
installIOSInputZoomGuard();
installStaleBundleReload();
// The pan-x edge fade (utils/panXFade.ts), before mount so the first
// blocks rendered are faded in their first frame.
installPanXFade();
// How a remote screen satisfies a step-up gate. Installed into the
// transport rather than imported by it (the ceremony is itself two RPCs),
// and installed HERE so it covers every `//ao:stepup` method in the app
// from the first call — including the pairing screen's, which mounts
// below without the rest of the app.
installStepUpProof();
// Names the computer, what the page knows about the two versions and the
// remedy in the message of every call a computer's dispatcher refused. The
// transport's own sentence stands without it (transport/dispatchRefusal.ts).
installVersionMismatchWording();
// Names the computer in every connection failure the transport raises, so
// "Nexus is offline." rather than an anonymous transport sentence
// (transport/disconnectWording.ts).
installConnectionErrorNaming();
// Every registration one startup store makes into another (listeners,
// observers, sources, bridges), before anything mounts or connects.
// Installed for the page's life (lib/stores/wireAppStores.ts).
wireAppStores();
// On-demand memory accounting for console / CDP probes. The stub keeps
// the collector chunk out of the startup graph entirely; the dynamic
// import resolves from the module cache on every call after the first.
(window as Window & { __aoMemoryReport?: () => Promise<MemoryReport> }).__aoMemoryReport = () =>
  import('./lib/stores/memoryReport').then((m) => m.collectMemoryReport());
// How much of the reveal queue is still draining, for a bench or a profile
// whose measurement window has to outlast `provider:turn_completed`. Same
// Unlike the memory report, the idle-memory-trim gate already needs this
// module in every desktop build. Call it directly instead of issuing an
// ineffective dynamic import that cannot create a lazy chunk. The global is
// still installed in every build because a harness bench ships with UI_TRACE
// unset.
(window as Window & { __aoRevealDrain?: () => Promise<RevealDrainSummary> }).__aoRevealDrain = () =>
  revealDrainStats();
// Resolves once the item stream has applied, to every pane, each item event
// the page had queued when it was called: the fence a test waits on before
// it acts on live rows having landed. A read of the stream's own settlement
// count; it neither flushes nor delays anything.
(window as Window & { __aoItemEventsSettled?: () => Promise<void> }).__aoItemEventsSettled = () =>
  pendingItemEventsSettled() ?? Promise.resolve();

// A `#pair=` fragment means this page was opened from a pairing link
// (docs/specs/remote-access.md §4): mount the pairing screen instead of
// the app, and boot the app only after the flow finishes. Lazily
// imported so ordinary boots never load it. The fragment never reaches
// the server (fragments don't), and it is stripped before the app
// mounts so a reload after pairing is an ordinary boot.
//
// The phone shell reaches the same screen by a different door — a QR code
// the camera read rather than a URL the browser was navigated to — so the
// pairing mount below is shared, and there is one redemption flow in this
// app rather than one per way of arriving at it.
async function mountApp(): Promise<void> {
  const target = document.getElementById('app')!;
  // The shell's boot, and the only thing in this file that is not the
  // same for every client. It runs before anything mounts, because a
  // phone's home backend is not the origin that served it and the very
  // first fetch of the app's boot fan-out has to be addressed correctly
  // (lib/native/boot.ts, lib/transport/homeEndpoint.ts). A static import:
  // everything it needs is already in App's graph, and a lazy chunk here
  // would cost every desktop boot one round trip for a check that
  // answers "no shell" in a microsecond.
  const shell = prepareNativeShell();

  // The pairing hash is checked FIRST, for every client. A shell can
  // arrive with one too (the emulator smoke navigates to it, and an app
  // link would), and a shell that has never paired learns its endpoint
  // from the payload exactly as the first-run scanner's does.
  if (admitPairingLink()) {
    let payload: PairingPayload | null = null;
    let parseError = '';
    try {
      payload = parsePairingFragment(location.hash);
    } catch (err) {
      parseError = errString(err);
    }
    if (shell.shell && payload !== null) {
      const problem = adoptPairingEndpoint(payload);
      if (problem !== '') {
        payload = null;
        parseError = problem;
      }
    }
    await mountPairing(target, payload, parseError, shell.shell);
    return;
  }

  if (shell.shell && !shell.paired) {
    await mountFirstRun(target);
    return;
  }

  if (shell.shell) {
    await mountUnderLock(target);
    return;
  }
  if (isFrontendOnly()) {
    // Read the LOCAL profile catalog before mount loaders resolve the explicit
    // --connect computer. This starts its independent dials without waiting
    // for any computer to answer; an offline host never delays the window.
    // Enter through the existing RPC client so concurrent startup consumers
    // share its one bootstrap exchange and cannot spend the page ticket twice.
    try {
      await backendById(HOME_BACKEND)?.client.ready();
      await loadSystems();
      syncAttachedBackends();
      initializeSelectedBackend(attachedBackends());
    } catch (error) {
      // Still mount the connection banner and its retry action if the local
      // controller failed. A failed boot must never strand an empty window.
      console.error('Frontend connection setup failed:', error);
    }
  }
  mountBrowserApp(target);
}

/**
 * The pairing screen, and what happens on the other side of it.
 *
 * `redialAfterPairing` is AWAITED and the screen stays up for it. The app
 * issues its whole boot fan-out on mount, and a transport still
 * mid-redial rejects that fan-out wholesale — which is the burst of
 * errors a freshly paired browser was shown for a pairing that worked
 * (see wsClient.redialAfterPairing). The wait is bounded there, so an
 * unreachable backend still mounts the app and lets its own banner say
 * so.
 */
async function mountPairing(
  target: HTMLElement,
  payload: PairingPayload | null,
  parseError: string,
  shell: boolean,
): Promise<void> {
  const { default: PairingScreen } = await import(
    './lib/components/pairing/PairingScreen.svelte'
  );
  let backend = '';
  if (shell && payload) {
    try {
      backend = pairingBackendKey(payload);
    } catch (error) {
      payload = null;
      parseError = errString(error);
    }
  }
  const { createPairingConnector } = await import(
    './lib/components/pairing/pairingConnector'
  );
  const connector = createPairingConnector(
    async () => (shell ? backendById(backend)?.client : wsClient),
    shell
      ? async () => {
          prepareNativeShell();
          setSelectedBackend(backend);
        }
      : undefined,
  );
  let screen: ReturnType<typeof mount> | null = null;
  screen = mount(PairingScreen, {
    target,
    props: {
      payload,
      parseError,
      backend,
      connect: connector.connect,
      onDone: () => {
        history.replaceState(null, '', location.pathname + location.search);
        void (async () => {
          await connector.ensureConnectedOnDone();
          if (screen) await unmount(screen);
          if (shell) {
            await mountUnderLock(target);
            return;
          }
          mountBrowserApp(target);
        })();
      },
    },
  });
}

/**
 * A phone that has never paired: one screen with one button. What the
 * camera reads is the same payload a `#pair=` fragment carries, and the
 * screen has already set the home endpoint from it by the time this
 * callback runs, so the pairing flow below is the ordinary one.
 */
async function mountFirstRun(target: HTMLElement): Promise<void> {
  const { default: FirstRunScreen } = await import(
    './lib/components/native/FirstRunScreen.svelte'
  );
  let screen: ReturnType<typeof mount> | null = null;
  screen = mount(FirstRunScreen, {
    target,
    props: {
      onScanned: (payload: PairingPayload) => {
        void (async () => {
          if (screen) await unmount(screen);
          screen = null;
          await mountPairing(target, payload, '', true);
        })();
      },
    },
  });
}

/**
 * The lock sits over a MOUNTED app rather than in front of one that has
 * not booted, and both reasons are about what the person sees: the app
 * behind the gate is warm the moment it passes rather than starting its
 * boot fan-out then, and a resume that re-locks does not throw away the
 * thread they were reading.
 *
 * The lock screen is mounted BEFORE the app, so a phone never flashes a
 * transcript on its way to being locked.
 */
async function mountUnderLock(target: HTMLElement): Promise<void> {
  const overlay = document.createElement('div');
  overlay.id = 'app-lock';
  document.body.appendChild(overlay);
  const surface = createLockSurface(overlay);

  let lockScreen: ReturnType<typeof mount> | null = null;
  let unlock: () => void = () => {};
  const show = (locked: boolean): void => {
    // The app under the gate is INERT while it is locked: the lock
    // screen paints over it, and inert is what keeps focus, the
    // keyboard and a screen reader from reaching what the paint hides.
    // Publish native lock state synchronously before App mounts so a
    // restored focused pane cannot mark read under the cover on cold boot.
    setNativeAppLocked(locked);
    surface.setLocked(locked);
    if (locked && lockScreen === null) {
      lockScreen = mount(LockScreen, { target: overlay, props: { onUnlock: () => unlock() } });
      return;
    }
    if (!locked && lockScreen !== null) {
      void unmount(lockScreen);
      lockScreen = null;
    }
  };

  show(true);
  mount(App, { target });
  const lock = await installNativeShell(show);
  unlock = () => void lock.unlock();
  // A shell whose platform offers no gate at all answers unlocked, and
  // the screen has to come down for it — otherwise a phone with no
  // biometric plugin would be a permanent lock screen.
  show(lock.locked());
}

function mountBrowserApp(target: HTMLElement): void {
  const overlay = document.createElement('div');
  overlay.id = 'browser-lock';
  document.body.appendChild(overlay);
  const surface = createLockSurface(overlay);
  installBrowserLock(surface.setLocked);
  mount(BrowserLockScreen, { target: overlay });
  mount(App, { target });
}

// Ticketless pairing links share origin, path, and query with the ordinary
// app URL, so pasting or opening one in an already-loaded tab fires
// `hashchange` instead of reloading the document. Reload into a clean boot so
// `mountApp` mounts PairingScreen without stale app state or sockets.
window.addEventListener('hashchange', () => {
  if (admitPairingLink()) location.reload();
});

void mountApp();
