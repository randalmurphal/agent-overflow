import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import { tick } from 'svelte';
import type { TransportStatusSnapshot } from '../../transport/wsClient';

// The component reads the transport snapshot through the store; drive it
// from a hoisted holder so each test can pick the connection state before
// rendering. (vi.hoisted avoids the TDZ footgun of referencing a plain
// top-level `let` from inside the hoisted vi.mock factory.)
const h = vi.hoisted(() => ({
  snapshot: { status: 'connected', nextAttemptAt: null } as TransportStatusSnapshot,
  retry: vi.fn(),
  redialAfterSignIn: vi.fn(async () => {}),
  /** Backends with a recovery out, mapped to whether it is a resync. */
  recovering: new Map<string, boolean>(),
  recoveryListeners: new Set<(id: string, phase: 'start' | 'complete' | 'cancel') => void>(),
}));

vi.mock('../../stores/transportRecovery', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../stores/transportRecovery')>()),
  isBackendRecovering: (id: string) => h.recovering.has(id),
  isBackendResyncing: (id: string) => h.recovering.get(id) === true,
  onBackendRecovery: (listener: (id: string, phase: 'start' | 'complete' | 'cancel') => void) => {
    h.recoveryListeners.add(listener);
    return () => h.recoveryListeners.delete(listener);
  },
}));

// Partial mock: only the two exports this component drives are replaced. A
// whole-module factory would have to re-declare every export, so any new one
// silently becomes undefined here.
vi.mock('../../stores/transportStatus.svelte', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../stores/transportStatus.svelte')>()),
  getTransportStatus: () => h.snapshot,
  retryTransport: () => h.retry(),
  redialAfterSignIn: () => h.redialAfterSignIn(),
}));

import TransportStatusBanner from './TransportStatusBanner.svelte';
import { setApkOffer, setApkUpdateDriver, setApkUpdatePhase } from '../../stores/apkUpdate.svelte';
import ComputerTransportStatus from './ComputerTransportStatus.svelte';
import {
  __setBackendBannerStalledForTest,
  __setBackendStatusForTest,
  backendBannerStalled,
  BANNER_STALL_MS,
  markBannerRetryRequested,
  UNREACHABLE_SETTLE_MS,
} from '../../stores/transportStatus.svelte';
import { setClientLease } from '../../transport/lease';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { formatCalendarDate, formatTimeOfDay } from '../../utils/format';
import {
  clearBundleNotice,
  noteBundleReady,
  noteBundleTooOld,
} from '../../stores/bundleNotice.svelte';
import { hasPairedSession } from '../../transport/deviceSession';
import {
  __resetHomeEndpointForTest,
  setHomeEndpoint,
  storeBackendEndpoint,
  storedBackendEndpoint,
} from '../../transport/homeEndpoint';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { closeSettingsOverlay, getSettingsComputer, getSettingsSection, isSettingsOpen, requestedComputerConnectionDetails } from '../../stores/settingsOverlay.svelte';
import { pairViewOnly, resetToLocalPage } from '../../../test/helpers/scopes';
import { setSelectedBackend } from '../../stores/selectedBackend.svelte';

// The banner is gated behind a 1s boot grace (so a momentary pre-handshake
// disconnect doesn't flash on mount). Trip it with fake timers.
async function settleBootGrace(): Promise<void> {
  await tick();
  await vi.advanceTimersByTimeAsync(1100);
  await tick();
}

/** Publish a recovery phase the way stores/transportRecovery does: the
 *  record is updated before listeners hear the phase. */
function recover(id: string, phase: 'start' | 'complete' | 'cancel', resumed = false): void {
  if (phase === 'start') h.recovering.set(id, resumed);
  else h.recovering.delete(id);
  for (const listener of h.recoveryListeners) listener(id, phase);
}

beforeEach(() => {
  h.recovering.clear();
  h.recoveryListeners.clear();
});

describe('<TransportStatusBanner>', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    h.snapshot = { status: 'connected', nextAttemptAt: null };
    h.retry.mockClear();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("reports this page's own connection while the chosen computer is not one it has", async () => {
    setSelectedBackend('not-attached');
    const view = render(TransportStatusBanner);
    await settleBootGrace();
    expect(view.queryByTestId('transport-status-banner')).toBeNull();
    view.unmount();

    h.snapshot = { status: 'disconnected', nextAttemptAt: null };
    const down = render(TransportStatusBanner);
    await settleBootGrace();
    expect(down.getByTestId('transport-status-banner')).toHaveTextContent('Disconnected from the agent backend.');
    await fireEvent.click(down.getByTestId('transport-status-retry'));
    expect(h.retry).toHaveBeenCalledTimes(1);
  });

  it('reserves no layout height on the happy path (connected)', async () => {
    h.snapshot = { status: 'connected', nextAttemptAt: null };
    const { container, queryByTestId } = render(TransportStatusBanner);
    await tick();

    // The regression this overlay change fixed: there must be no
    // always-present wrapper holding vertical space above the chat header.
    expect(queryByTestId('transport-status-banner')).toBeNull();
    expect(container.querySelector('[data-testid="transport-status-slot"]')).toBeNull();
    expect(container.querySelector('.min-h-7')).toBeNull();
  });

  it('stays quiet during a brief resume check and shows Checking connection once stalled', async () => {
    h.snapshot = { status: 'connected', nextAttemptAt: null, checkingConnection: true };
    const view = render(TransportStatusBanner);
    await tick();
    expect(view.queryByTestId('transport-status-banner')).toBeNull();

    __setBackendBannerStalledForTest('', true);
    await tick();
    expect(view.getByTestId('transport-status-banner')).toHaveTextContent('Checking connection…');
    expect(view.queryByTestId('transport-status-dismiss')).toBeNull();
    await fireEvent.click(view.getByTestId('transport-status-retry'));
    expect(h.retry).toHaveBeenCalledOnce();
  });

  it('keeps sync visible once stalled until this computer finishes recovery and removes the subscription', async () => {
    h.recovering.set('', true);
    const view = render(TransportStatusBanner);
    await tick();
    // Brief resync stays quiet before the no-progress stall threshold.
    expect(view.queryByTestId('transport-status-banner')).toBeNull();

    __setBackendBannerStalledForTest('', true);
    await tick();
    expect(view.getByTestId('transport-status-banner')).toHaveTextContent('Syncing…');
    expect(view.queryByTestId('transport-status-dismiss')).toBeNull();
    recover('other', 'start', true);
    recover('other', 'complete');
    await tick();
    expect(view.getByTestId('transport-status-banner')).toHaveTextContent('Syncing…');
    recover('', 'complete');
    await tick();
    await vi.advanceTimersByTimeAsync(200);
    expect(view.queryByTestId('transport-status-banner')).toBeNull();
    view.unmount();
    expect(h.recoveryListeners.size).toBe(0);
  });

  it('shows sync for a stalled reconnect and nothing for the first connection\'s recovery', async () => {
    __setBackendBannerStalledForTest('', true);
    const view = render(TransportStatusBanner);
    await tick();
    recover('', 'start', false);
    await tick();
    expect(view.queryByTestId('transport-status-banner')).toBeNull();
    recover('', 'complete');
    await tick();
    expect(view.queryByTestId('transport-status-banner')).toBeNull();

    recover('', 'start', true);
    await tick();
    expect(view.getByTestId('transport-status-banner')).toHaveTextContent('Syncing…');
    recover('', 'complete');
    await tick();
    await vi.advanceTimersByTimeAsync(200);
    expect(view.queryByTestId('transport-status-banner')).toBeNull();
  });

  it('mounts with no strip while the first connection recovers', async () => {
    h.recovering.set('', false);
    const view = render(TransportStatusBanner);
    await tick();
    expect(view.queryByTestId('transport-status-banner')).toBeNull();
  });

  // Compact keeps the banner in the layout. A fade-out there held its row
  // after the sync ended, while the sidebar rows under it were already live,
  // and the late collapse moved a row out from under a pressed tap.
  it('drops the compact row the moment the sync ends, and fades the desktop overlay', async () => {
    for (const compact of [true, false]) {
      setCompactLayoutForTest(compact);
      try {
        __setBackendBannerStalledForTest('', true);
        h.recovering.set('', true);
        const view = render(TransportStatusBanner);
        await tick();
        expect(view.getByTestId('transport-status-banner')).toHaveTextContent('Syncing…');
        recover('', 'complete');
        await tick();
        const banner = view.queryByTestId('transport-status-banner');
        if (compact) {
          expect(banner).toBeNull();
        } else {
          expect(banner).not.toBeNull();
          expect(banner!.parentElement!.inert).toBe(true);
          await vi.advanceTimersByTimeAsync(200);
          expect(view.queryByTestId('transport-status-banner')).toBeNull();
        }
        view.unmount();
      } finally {
        setCompactLayoutForTest(false);
      }
    }
  });

  // A tap's click comes after its release and is hit-tested against the
  // layout as it is then. A row that went between the press and the click
  // moved the pressed control out from under the tap, so compact keeps the
  // row's height until the tap completes (utils/tapHold.ts).
  it('keeps the compact row under a tap pressed as the sync ends, until its click', async () => {
    const height = vi.spyOn(HTMLElement.prototype, 'offsetHeight', 'get').mockReturnValue(30);
    const surface = document.createElement('div');
    surface.setAttribute('data-transport-tap-hold', '');
    const pressed = document.createElement('button');
    surface.appendChild(pressed);
    document.body.appendChild(surface);
    const press = (type: string) =>
      pressed.dispatchEvent(new PointerEvent(type, { bubbles: true, pointerId: 1, pointerType: 'touch', isPrimary: true }));
    const endSync = async () => {
      recover('', 'complete');
      await tick();
    };
    try {
      for (const compact of [true, false]) {
        setCompactLayoutForTest(compact);
        __setBackendBannerStalledForTest('', true);
        h.recovering.set('', true);
        const view = render(TransportStatusBanner);
        await tick();
        expect(view.getByTestId('transport-status-banner')).toHaveTextContent('Syncing…');
        press('pointerdown');
        await endSync();
        press('pointerup');
        await tick();
        if (compact) {
          expect(view.queryByTestId('transport-status-banner')).toBeNull();
          expect(view.getByTestId('transport-status-held-row').style.height).toBe('30px');
          pressed.click();
          await tick();
        } else {
          await vi.advanceTimersByTimeAsync(200);
        }
        expect(view.queryByTestId('transport-status-held-row')).toBeNull();
        view.unmount();
      }

      // Leaving the compact layout during a tap drops the row it held.
      setCompactLayoutForTest(true);
      __setBackendBannerStalledForTest('', true);
      h.recovering.set('', true);
      const view = render(TransportStatusBanner);
      await tick();
      press('pointerdown');
      await endSync();
      expect(view.getByTestId('transport-status-held-row')).toBeInTheDocument();
      setCompactLayoutForTest(false);
      await tick();
      expect(view.queryByTestId('transport-status-held-row')).toBeNull();
      view.unmount();
    } finally {
      setCompactLayoutForTest(false);
      surface.remove();
      height.mockRestore();
    }
  });

  it('keeps the desktop overlay positioning when disconnected', async () => {
    h.snapshot = { status: 'disconnected', nextAttemptAt: null };
    const { getByTestId, queryByTestId } = render(TransportStatusBanner);
    await settleBootGrace();

    const banner = getByTestId('transport-status-banner');
    // Compact overrides positioning to keep its Back button reachable;
    // the multihost browser flow proves hit testing in both layouts.
    const wrapper = banner.parentElement!;
    expect(wrapper.className).toContain('absolute');
    expect(wrapper.className).toContain('top-(--ao-mac-titlebar-h)');
    expect(wrapper.className).toContain('inset-x-0');
    expect(wrapper.className).toContain('bg-surface-1');
    expect(banner.className).not.toContain('min-h-7');
    expect(banner.textContent).toContain('Disconnected from the agent backend.');
    // Only a connected notice (a failed boot phase or a bundle notice)
    // earns a dismiss; a connection problem is live state and clears
    // itself (or offers its own recovery buttons).
    expect(queryByTestId('transport-status-dismiss')).toBeNull();
  });

  // Retry stays available in every one of these: it un-latches the client
  // or wakes the ladder for one user-initiated attempt
  // (wsClient.triggerReconnect).
  it.each([
    // A refused credential (backend restarted, tokens are per-launch) is
    // terminal: the wsClient has stopped retrying, so this banner is the
    // entire recovery story and must name the action that works.
    ['names the recovery action when the backend refuses the credential', 'unauthorized', 'This browser is not signed in to this computer. Open a new link from Agent Overflow on that computer.', ['Reconnecting']],
    // The other terminal state, and the one whose remedy is different in
    // kind: this page loads fine, the backend simply will not open a
    // socket for it until the device is paired. Telling this person to
    // reopen a share link would send them around the loop they are
    // already in.
    ['names the pairing action when the backend admits paired devices only', 'pairing-required', 'Pair this device to use this backend.', ['share link', 'Reconnecting']],
  ] as const)('%s', async (_name, status, sentence, absent) => {
    // The client publishes these states with nextAttemptAt: null (nothing
    // is scheduled). Feed a stale timestamp anyway — no countdown may
    // leak out of them, whatever the snapshot carries, because it would
    // promise a recovery that is not coming.
    h.snapshot = { status, nextAttemptAt: Date.now() + 5_000 };
    const { getByTestId } = render(TransportStatusBanner);
    await settleBootGrace();

    const banner = getByTestId('transport-status-banner');
    expect(banner.dataset.status).toBe(status);
    expect(banner.textContent).toContain(sentence);
    for (const text of absent) expect(banner.textContent).not.toContain(text);
    expect(getByTestId('transport-status-retry')).not.toBeNull();
  });

  it.each([
    // A ladder reconnecting for minutes goes dormant: one probe every five
    // minutes, nothing else on the network. A countdown restarting from 300
    // every time would read as "nearly back" forever, so the banner states
    // the fact and says when the connection was last alive. No countdown
    // may leak out beside it: the two sentences answer the same question
    // and one of them would be wrong.
    ['states the fact and the last-seen time while the ladder is dormant', 280_000, true, 12 * 60_000, 'Offline. Last seen 12m ago. Checking every 5 minutes.', ['Reconnecting in']],
    // The ordinary ladder is untouched by dormancy existing.
    ['keeps the countdown while the ladder is still climbing', 4_000, false, 12 * 60_000, 'Reconnecting in', ['Last seen']],
    // A page that has never reached its backend has no last-seen moment to
    // report, and the banner invents none — it drops the clause and keeps
    // the sentence. It must NOT fall back to the countdown: the ladder
    // really is at one probe per five minutes, and a number ticking down
    // from 300 would describe a cadence that is not happening.
    ['drops only the last-seen clause when dormant with nothing ever connected', 4_000, true, null, 'Offline. Checking every 5 minutes.', ['Last seen', 'Reconnecting in']],
  ] as const)('%s', async (_name, nextIn, dormant, lastSeenAgo, sentence, absent) => {
    h.snapshot = {
      status: 'reconnecting',
      nextAttemptAt: Date.now() + nextIn,
      dormant,
      lastConnectedAt: lastSeenAgo === null ? null : Date.now() - lastSeenAgo,
    };
    const { getByTestId } = render(TransportStatusBanner);
    await settleBootGrace();

    const banner = getByTestId('transport-status-banner');
    expect(banner.dataset.status).toBe('reconnecting');
    expect(banner.textContent).toContain(sentence);
    for (const text of absent) expect(banner.textContent).not.toContain(text);
    expect(getByTestId('transport-status-retry')).not.toBeNull();
  });

  // A paired computer that is off keeps its ladder dialing for as long as it
  // is off. Its strip states when it was last reached, and that sentence
  // does not change from one attempt to the next.
  it("says a paired computer is offline in one still sentence, through its attempts", async () => {
    // Local noon: the sentence names a time of day only while it and the
    // drop fall on the same day.
    vi.setSystemTime(new Date(2026, 0, 15, 12, 0, 0));
    const laptop = stageBackend();
    try {
      const lastConnectedAt = Date.now() - 60_000;
      const down = (nextAttemptAt: number): void => __setBackendStatusForTest('laptop', {
        status: 'reconnecting', nextAttemptAt, dormant: false, lastConnectedAt,
      });
      down(Date.now() + 4_000);
      const { getByTestId, queryByTestId } = render(ComputerTransportStatus, { backend: 'laptop' });
      await settleBootGrace();
      // A drop shows only once it has lasted the settle time.
      expect(queryByTestId('transport-status-banner')).toBeNull();
      await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS);
      const banner = getByTestId('transport-status-banner');
      const said = `Offline since ${formatTimeOfDay(lastConnectedAt)}.`;
      expect(banner).toHaveTextContent(said);
      for (let attempt = 0; attempt < 3; attempt++) {
        await vi.advanceTimersByTimeAsync(4_000);
        down(Date.now() + 8_000);
        await tick();
        expect(banner).toHaveTextContent(said);
        expect(banner.textContent).not.toContain('Reconnecting in');
      }
      await fireEvent.click(getByTestId('transport-status-retry'));
      expect(laptop.reconnect).toHaveBeenCalledOnce();
    } finally {
      resetStagedBackends();
    }
  });

  // The strip's clock is the 1 Hz interval this computer's countdown and
  // last-seen sentence read. A paired computer's strip reads neither, so it
  // installs none; this computer's strip, shown the same way, does.
  it("runs no clock for a paired computer's strip, and one for this computer's", async () => {
    stageBackend();
    const setInterval = vi.spyOn(globalThis, 'setInterval');
    try {
      const ticks = () => setInterval.mock.calls.filter(([, ms]) => ms === 1000).length;
      __setBackendStatusForTest('laptop', { status: 'reconnecting', nextAttemptAt: Date.now() + 4_000, lastConnectedAt: Date.now() - 60_000 });
      const paired = render(ComputerTransportStatus, { backend: 'laptop' });
      await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS);
      expect(paired.getByTestId('transport-status-banner')).toBeInTheDocument();
      await vi.advanceTimersByTimeAsync(5_000);
      expect(ticks()).toBe(0);
      paired.unmount();

      h.snapshot = { status: 'reconnecting', nextAttemptAt: Date.now() + 4_000 };
      const home = render(TransportStatusBanner);
      await settleBootGrace();
      expect(home.getByTestId('transport-status-banner')).toBeInTheDocument();
      expect(ticks()).toBe(1);
    } finally {
      setInterval.mockRestore();
      resetStagedBackends();
    }
  });

  // A resume check runs while the socket is still open, on every return to
  // the app. A paired computer's strip waits for the settle time for that
  // reason too; this computer's says it is checking at once.
  it('shows no resume check for a paired computer, and shows it for this computer once stalled', async () => {
    stageBackend();
    try {
      __setBackendStatusForTest('laptop', { status: 'connected', nextAttemptAt: null, checkingConnection: true });
      const paired = render(ComputerTransportStatus, { backend: 'laptop' });
      await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS * 2);
      expect(paired.queryByTestId('transport-status-banner')).toBeNull();
      paired.unmount();

      h.snapshot = { status: 'connected', nextAttemptAt: null, checkingConnection: true };
      const home = render(TransportStatusBanner);
      await settleBootGrace();
      expect(home.queryByTestId('transport-status-banner')).toBeNull();
      __setBackendBannerStalledForTest('', true);
      await tick();
      expect(home.getByTestId('transport-status-banner')).toHaveTextContent('Checking connection…');
    } finally {
      resetStagedBackends();
    }
  });

  it('postpones the stall timer while real inbound progress arrives and trips after 4s of silence', async () => {
    const laptop = stageBackend({ id: 'laptop', status: 'reconnecting' });
    try {
      expect(backendBannerStalled('laptop')).toBe(false);

      // Repeated progress every 3s (< 4s) keeps the banner suppressed indefinitely.
      for (let i = 0; i < 6; i++) {
        await vi.advanceTimersByTimeAsync(BANNER_STALL_MS - 1_000);
        expect(backendBannerStalled('laptop')).toBe(false);
        laptop.emitProgress();
      }

      // 4s without progress trips stalled.
      await vi.advanceTimersByTimeAsync(BANNER_STALL_MS - 1);
      expect(backendBannerStalled('laptop')).toBe(false);
      await vi.advanceTimersByTimeAsync(1);
      expect(backendBannerStalled('laptop')).toBe(true);
    } finally {
      resetStagedBackends();
    }
  });

  it('clears stall state on background enter and grants fresh foreground grace on return', async () => {
    stageBackend({ id: 'laptop', status: 'reconnecting' });
    try {
      await vi.advanceTimersByTimeAsync(BANNER_STALL_MS);
      expect(backendBannerStalled('laptop')).toBe(true);

      // Entering background immediately clears stalled so visibility/lease order cannot flash.
      setClientLease('background');
      expect(backendBannerStalled('laptop')).toBe(false);
      await vi.advanceTimersByTimeAsync(BANNER_STALL_MS * 3);
      expect(backendBannerStalled('laptop')).toBe(false);

      // Returning to foreground starts a fresh 4s grace window.
      setClientLease('active');
      expect(backendBannerStalled('laptop')).toBe(false);
      await vi.advanceTimersByTimeAsync(BANNER_STALL_MS - 1);
      expect(backendBannerStalled('laptop')).toBe(false);
      await vi.advanceTimersByTimeAsync(1);
      expect(backendBannerStalled('laptop')).toBe(true);
    } finally {
      setClientLease('active');
      resetStagedBackends();
    }
  });

  it('marks stalled immediately when the user presses Retry', () => {
    stageBackend({ id: 'laptop', status: 'reconnecting' });
    try {
      expect(backendBannerStalled('laptop')).toBe(false);
      markBannerRetryRequested('laptop');
      expect(backendBannerStalled('laptop')).toBe(true);
    } finally {
      resetStagedBackends();
    }
  });

  it('keeps rendering a persistent notice instead of Reconnecting/Retry during an unstalled transient drop', async () => {
    h.snapshot = { status: 'connected', nextAttemptAt: null };
    const { getByTestId, queryByTestId } = render(TransportStatusBanner);
    await tick();

    // Transient reconnect after having connected, before the 4s stall threshold:
    // the persistent notice must stay clean without flipping to Reconnecting/Retry.
    h.snapshot = { status: 'reconnecting', nextAttemptAt: Date.now() + 2_000 };
    __setBackendBannerStalledForTest('', false);
    noteBundleReady('0.0.21');
    await tick();
    const banner = getByTestId('transport-status-banner');
    expect(banner.textContent).toContain('A newer Agent Overflow is ready.');
    expect(banner.textContent).not.toContain('Reconnecting');
    expect(queryByTestId('transport-status-retry')).toBeNull();
    expect(queryByTestId('transport-status-dismiss')).not.toBeNull();
  });

  it('names the day a paired computer was last reached once it is not today, and nothing it never had', async () => {
    stageBackend();
    try {
      const lastConnectedAt = Date.now() - 3 * 86_400_000;
      __setBackendStatusForTest('laptop', { status: 'reconnecting', nextAttemptAt: Date.now() + 4_000, lastConnectedAt });
      const { getByTestId } = render(ComputerTransportStatus, { backend: 'laptop' });
      await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS);
      expect(getByTestId('transport-status-banner'))
        .toHaveTextContent(`Offline since ${formatCalendarDate(lastConnectedAt)}, ${formatTimeOfDay(lastConnectedAt)}.`);
      __setBackendStatusForTest('laptop', { status: 'reconnecting', nextAttemptAt: Date.now() + 4_000, lastConnectedAt: null });
      await tick();
      expect(getByTestId('transport-status-banner').textContent).toMatch(/Offline\.(?! since)/);
    } finally {
      resetStagedBackends();
    }
  });

  // The strip leaves when the paired computer is reached; catching up after
  // the drop is not one more thing shown and hidden.
  it("shows nothing for a paired computer's resync after a reconnect", async () => {
    stageBackend();
    try {
      __setBackendStatusForTest('laptop', { status: 'reconnecting', nextAttemptAt: null });
      const { queryByTestId } = render(ComputerTransportStatus, { backend: 'laptop' });
      await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS);
      expect(queryByTestId('transport-status-banner')).not.toBeNull();
      __setBackendStatusForTest('laptop', { status: 'connected', nextAttemptAt: null });
      recover('laptop', 'start', true);
      await vi.advanceTimersByTimeAsync(500);
      expect(queryByTestId('transport-status-banner')).toBeNull();
      recover('laptop', 'complete', true);
    } finally {
      resetStagedBackends();
    }
  });

  // An offline paired computer whose pairing this desktop holds links to
  // its addresses: Settings opens on its card, which opens its details.
  it('links an offline paired computer to its connection details, and only one this page holds', async () => {
    stageBackend();
    try {
      __setBackendStatusForTest('laptop', { status: 'reconnecting', nextAttemptAt: Date.now() + 4_000, lastConnectedAt: Date.now() - 60_000 });
      const paired = render(ComputerTransportStatus, { backend: 'laptop' });
      await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS);
      await fireEvent.click(paired.getByTestId('transport-status-connection-details'));
      expect(isSettingsOpen()).toBe(true);
      expect(getSettingsSection()).toBe('systems');
      expect(getSettingsComputer()).toBe('laptop');
      expect(requestedComputerConnectionDetails()).toBe('laptop');
      closeSettingsOverlay();

      // Connected again: nothing to look into.
      __setBackendStatusForTest('laptop', { status: 'connected', nextAttemptAt: null });
      await vi.advanceTimersByTimeAsync(500);
      expect(paired.queryByTestId('transport-status-connection-details')).toBeNull();
      paired.unmount();

      // A paired browser holds no `host`, so it holds none of this desktop's pairings.
      await pairViewOnly();
      __setBackendStatusForTest('laptop', { status: 'reconnecting', nextAttemptAt: Date.now() + 4_000, lastConnectedAt: Date.now() - 60_000 });
      const viewer = render(ComputerTransportStatus, { backend: 'laptop' });
      await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS);
      expect(viewer.getByTestId('transport-status-banner')).toBeInTheDocument();
      expect(viewer.queryByTestId('transport-status-connection-details')).toBeNull();
      viewer.unmount();
      resetToLocalPage();

      // This computer's own strip: its routes are its listeners, not a pairing.
      h.snapshot = { status: 'disconnected', nextAttemptAt: null };
      const home = render(TransportStatusBanner);
      await settleBootGrace();
      expect(home.getByTestId('transport-status-banner')).toBeInTheDocument();
      expect(home.queryByTestId('transport-status-connection-details')).toBeNull();
    } finally {
      resetToLocalPage();
      resetStagedBackends();
    }
  });

  it('forces a reconnect when Retry is clicked', async () => {
    h.snapshot = { status: 'disconnected', nextAttemptAt: null };
    const { getByTestId } = render(TransportStatusBanner);
    await settleBootGrace();

    await fireEvent.click(getByTestId('transport-status-retry'));
    expect(h.retry).toHaveBeenCalledOnce();
  });

  // A page whose origin is not its backend's (the phone shell) cannot be
  // navigated to a new pairing link and cannot run a passkey ceremony
  // bound to the backend's domain. Its recovery is to forget home and
  // boot into "scan a code" again.
  it('offers Pair again, and no passkey, when the page is served from its own origin', async () => {
    setHomeEndpoint('https://desk.tail-scale.ts.net:7777');
    storeBackendEndpoint('', 'https://desk.tail-scale.ts.net:7777');
    try {
      h.snapshot = { status: 'unauthorized', nextAttemptAt: null };
      const { getByTestId, queryByTestId } = render(TransportStatusBanner);
      await settleBootGrace();

      expect(queryByTestId('transport-status-passkey')).toBeNull();
      const again = getByTestId('transport-status-pair-again');
      expect(storedBackendEndpoint('')).toBe('https://desk.tail-scale.ts.net:7777');

      await fireEvent.click(again);
      expect(storedBackendEndpoint('')).toBe('');
      expect(hasPairedSession()).toBe(false);
    } finally {
      __resetHomeEndpointForTest();
      localStorage.clear();
    }
  });

  it('offers no Pair again on a page that is its backend\'s own origin', async () => {
    h.snapshot = { status: 'unauthorized', nextAttemptAt: null };
    const { queryByTestId } = render(TransportStatusBanner);
    await settleBootGrace();
    expect(queryByTestId('transport-status-pair-again')).toBeNull();
  });
});

// The phone shell's update channel says at most two things, and this is
// the strip they are said in. Everything else bundle sync does — picking
// a backend, downloading, verifying, staging, rolling back — is silent
// (stores/bundleNotice.svelte.ts).
describe('<TransportStatusBanner> and the bundle notice', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    h.snapshot = { status: 'connected', nextAttemptAt: null };
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('shows a staged bundle as a restart, with no button to press', async () => {
    noteBundleReady('0.0.21');
    const { getByTestId, queryByTestId } = render(TransportStatusBanner);
    await tick();

    const banner = getByTestId('transport-status-banner');
    expect(banner.textContent).toContain(
      'A newer Agent Overflow is ready. It loads the next time the app starts.',
    );
    // Nothing to retry: the transport is fine, and the swap happens on
    // the next cold start whether or not anybody acknowledges it.
    expect(queryByTestId('transport-status-retry')).toBeNull();
  });

  it('keeps dismissal stable on reconnect and clears obsolete update notices', async () => {
    // Every connection state clears itself; a staged bundle waits for a
    // restart the person chooses. Without a dismiss the strip sat over
    // the compact thread header for the rest of the session, eating its
    // taps (first real-phone run, 2026-09-04).
    noteBundleReady('0.0.21');
    const { getByTestId, queryByTestId } = render(TransportStatusBanner);
    await tick();

    await fireEvent.click(getByTestId('transport-status-dismiss'));
    await tick();
    expect(queryByTestId('transport-status-banner')).toBeNull();
    noteBundleReady('0.0.21');
    await tick();
    expect(queryByTestId('transport-status-banner')).toBeNull();
    clearBundleNotice();
    noteBundleReady('0.0.21');
    await tick();
    expect(queryByTestId('transport-status-banner')).not.toBeNull();
    clearBundleNotice();
    await tick();
    await vi.advanceTimersByTimeAsync(200);
    expect(queryByTestId('transport-status-banner')).toBeNull();
  });

  it('names the machine a phone is too old for', async () => {
    noteBundleTooOld('desk');
    const { getByTestId } = render(TransportStatusBanner);
    await tick();
    expect(getByTestId('transport-status-banner').textContent).toContain(
      'This app is too old for desk. Install a newer Agent Overflow on this phone.',
    );
  });

  it('offers the advertised APK beside the too-old sentence, and opens Updates on the tap', async () => {
    const install = vi.fn(async () => {});
    setApkUpdateDriver({ install, cancel: async () => {}, allowInstalls: async () => {}, confirm: async () => {} }, { versionCode: 18, versionName: '1.4.0' });
    noteBundleTooOld('desk');
    const { getByTestId, queryByTestId } = render(TransportStatusBanner);
    await tick();
    // No APK advertised: the sentence alone.
    expect(queryByTestId('transport-status-update-app')).toBeNull();
    setApkOffer({ version: '1.5.0', shellBuild: 19, backendName: 'desk' }, true);
    await tick();
    await fireEvent.click(getByTestId('transport-status-update-app'));
    expect(install).toHaveBeenCalledExactlyOnceWith({ version: '1.5.0', shellBuild: 19, backendName: 'desk' });
    expect(isSettingsOpen()).toBe(true);
    expect(getSettingsSection()).toBe('updates');
    // While it downloads the strip offers nothing more to press.
    setApkUpdatePhase('downloading');
    await tick();
    expect(queryByTestId('transport-status-update-app')).toBeNull();
    closeSettingsOverlay();
  });

  it('offers no APK beside a staged-bundle notice', async () => {
    setApkUpdateDriver({ install: async () => {}, cancel: async () => {}, allowInstalls: async () => {}, confirm: async () => {} }, { versionCode: 18, versionName: '1.4.0' });
    setApkOffer({ version: '1.5.0', shellBuild: 19, backendName: 'desk' }, true);
    noteBundleReady('0.0.21');
    const { queryByTestId } = render(TransportStatusBanner);
    await tick();
    expect(queryByTestId('transport-status-update-app')).toBeNull();
  });

  it('lets a staged bundle outrank a floor this phone is under', async () => {
    // A restart is an action; "update from the app store" is not one
    // this app can perform, and replacing the actionable sentence with
    // the unactionable one would be the wrong trade.
    noteBundleReady('0.0.21');
    noteBundleTooOld('laptop');
    const { getByTestId } = render(TransportStatusBanner);
    await tick();
    expect(getByTestId('transport-status-banner').textContent).toContain(
      'A newer Agent Overflow is ready.',
    );
  });

  it('handles passkey sign-in from a terminal banner: redials on success, ignores dismissal, surfaces failures', async () => {
    const { __resetPasskeyOfferForTest, setPasskeysAvailableFromBootstrap } = await import('../../transport/passkey');
    const { clearPairedSession } = await import('../../transport/deviceSession');
    const { jsonResponse, makeTokenGrantResponse, mockAssertionCredential, stubWebAuthn } = await import(
      '../../../test/helpers/auth'
    );
    let credResult: Credential | null = mockAssertionCredential('pk-banner');
    const restoreWebAuthn = stubWebAuthn({
      get: vi.fn(async () => credResult),
    });
    h.redialAfterSignIn.mockClear();
    try {
      h.snapshot = { status: 'pairing-required', nextAttemptAt: null };
      setPasskeysAvailableFromBootstrap(true);
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL) => {
          const url = String(input);
          if (url === '/auth/passkey/begin') {
            return jsonResponse({ ceremonyId: 'cer-b1', options: { challenge: 'AQID', rpId: 'localhost' } });
          }
          if (url === '/auth/passkey/finish') {
            return makeTokenGrantResponse({ sessionId: 'sess-banner', credential: 'cred-banner' });
          }
          return new Response('not found', { status: 404 });
        }),
      );

      const { getByTestId } = render(TransportStatusBanner);
      await settleBootGrace();
      const initialText = getByTestId('transport-status-banner').textContent;

      // 1. Success invokes signInWithPasskey and then redialAfterSignIn.
      await fireEvent.click(getByTestId('transport-status-passkey'));
      await vi.waitFor(() => expect(h.redialAfterSignIn).toHaveBeenCalledTimes(1));

      // 2. Dismissed prompt preserves the original banner text and does not redial.
      credResult = null;
      await fireEvent.click(getByTestId('transport-status-passkey'));
      await vi.waitFor(() =>
        expect((getByTestId('transport-status-passkey') as HTMLButtonElement).disabled).toBe(false),
      );
      expect(h.redialAfterSignIn).toHaveBeenCalledTimes(1);
      expect(getByTestId('transport-status-banner').textContent).toBe(initialText);

      // 3. Server refusal displays the formatted refusal message in the banner.
      credResult = mockAssertionCredential('pk-banner');
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL) => {
          const url = String(input);
          if (url === '/auth/passkey/begin') {
            return jsonResponse({ ceremonyId: 'cer-b2', options: { challenge: 'AQID', rpId: 'localhost' } });
          }
          return jsonResponse({ reason: 'passkey_refused' }, 401);
        }),
      );
      await fireEvent.click(getByTestId('transport-status-passkey'));
      await vi.waitFor(() =>
        expect(getByTestId('transport-status-banner').textContent).toContain(
          'That passkey could not be verified.',
        ),
      );
      expect(h.redialAfterSignIn).toHaveBeenCalledTimes(1);
    } finally {
      clearPairedSession();
      __resetPasskeyOfferForTest();
      restoreWebAuthn();
      vi.unstubAllGlobals();
    }
  });
});
