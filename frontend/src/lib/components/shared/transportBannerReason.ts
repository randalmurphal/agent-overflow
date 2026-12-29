import { isTerminalConnectionStatus } from '../../transport/connectionRefusal';
import type { TransportStatus } from '../../transport/wsClient';

/** What a computer's transport strip is showing, when it shows. */
export type TransportBannerReason = 'outage' | 'protocol-mismatch' | 'checking' | 'syncing' | 'notice';

export interface TransportBannerInput {
  /** A paired computer, as opposed to this page's own. */
  paired: boolean;
  status: TransportStatus;
  /** Connected backend advertises an incompatible wire protocol version. */
  protocolMismatch?: boolean;
  /** The connection is open and a resume check is asking it to answer. */
  checking: boolean;
  /** A reconnect's recovery is replaying what this page missed. */
  resyncing: boolean;
  /** `backendUnreachableSettled`: in an outage for the settle time without a break. */
  unreachableSettled: boolean;
  /**
   * True once the backend has been not-current in the foreground with no
   * inbound data progress for BANNER_STALL_MS, or the user explicitly pressed
   * Retry.
   */
  stalled: boolean;
  /** This page has been connected to the computer at least once. */
  hasEverConnected: boolean;
  /** The first connect has had its second of grace. */
  bootGraceExpired: boolean;
  /** A healthy-connection notice (a failed boot phase, a bundle notice). */
  notice: boolean;
}

/**
 * Whether a computer's strip shows now, and why: the one rule for it.
 *
 * A paired computer's strip shows a connection problem only once it has
 * been in an outage for the settle time AND has stalled in the foreground
 * (giving a returning backgrounded phone a fresh grace window to reconnect
 * without flashing). While connected, a protocol mismatch or notice still
 * shows immediately.
 *
 * This page's own computer suppresses transient checking, resyncing, and
 * reconnecting/disconnected banners until `stalled` (several seconds with
 * no inbound data progress). Terminal refusals (`unauthorized`,
 * `pairing-required`), protocol mismatches, restart `starting` progress,
 * and notices show immediately. On first connect before any connection has
 * landed, `bootGraceExpired` (1 s) gates initial disconnect feedback.
 */
export function transportBannerReason(input: TransportBannerInput): TransportBannerReason | null {
  const connected = input.status === 'connected';
  if (input.paired) {
    if (!connected) return input.unreachableSettled && input.stalled ? 'outage' : null;
    if (input.protocolMismatch) return 'protocol-mismatch';
    return input.notice ? 'notice' : null;
  }
  if (connected) {
    if (input.protocolMismatch) return 'protocol-mismatch';
    if (input.checking) return input.stalled ? 'checking' : (input.notice ? 'notice' : null);
    if (input.resyncing) return input.stalled ? 'syncing' : (input.notice ? 'notice' : null);
    return input.notice ? 'notice' : null;
  }
  if (input.status === 'starting') {
    if (input.hasEverConnected) return 'outage';
    return input.notice ? 'notice' : null;
  }
  if (isTerminalConnectionStatus(input.status)) {
    const shown = input.hasEverConnected || input.bootGraceExpired;
    return shown ? 'outage' : (input.notice ? 'notice' : null);
  }
  const shown = input.hasEverConnected ? input.stalled : input.bootGraceExpired;
  return shown ? 'outage' : (input.notice ? 'notice' : null);
}
