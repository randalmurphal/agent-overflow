// Wire protocol compatibility classification shared by WSClient, stores, and
// mismatch banners. Every comparison derives from PROTOCOL_VERSION generated
// from internal/transport/frame.go so the SPA and Go stay in lockstep.

import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { harnessPageProtocolVersion } from './harnessMode';

export type ProtocolCompatibility = 'compatible' | 'peer-outdated' | 'self-outdated';
export type ProtocolMismatchKind = 'peer-outdated' | 'self-outdated';

export interface ProtocolMismatch {
  readonly compatibility: ProtocolMismatchKind;
  readonly localProtocol: number;
  readonly peerProtocol: number;
  readonly peerVersion: string;
  readonly launchId: string;
}

/**
 * Channels that remain live across a peer-outdated mismatch so remote update
 * progress and verdicts continue streaming while ordinary traffic is gated.
 */
export const BRIDGE_EVENT_CHANNELS: ReadonlySet<string> = new Set([
  'service:update-status',
  'service:update-outcome',
]);

/** Map an omitted or non-positive wire protocol version onto protocol 1. */
export function normalizeProtocolVersion(value: unknown): number {
  if (typeof value === 'number' && Number.isFinite(value) && value >= 1) {
    return Math.trunc(value);
  }
  return 1;
}

/** The wire protocol dialect this page expects from connected backends. */
export function expectedProtocolVersion(): number {
  return harnessPageProtocolVersion() ?? PROTOCOL_VERSION;
}

/** Classify a backend's advertised protocol version against local. */
export function classifyProtocol(localProtocol: number, peerProtocol: number): ProtocolCompatibility {
  const local = normalizeProtocolVersion(localProtocol);
  const peer = normalizeProtocolVersion(peerProtocol);
  if (peer < local) return 'peer-outdated';
  if (peer > local) return 'self-outdated';
  return 'compatible';
}

/**
 * Derive the wire protocol mismatch verdict from a hello snapshot, or null when
 * no hello has arrived or the protocols match.
 */
export function protocolMismatchFromHello(
  hello: { protocolVersion: unknown; bundleVersion?: string; launchId?: string } | null,
): ProtocolMismatch | null {
  if (hello === null) return null;
  const peerProtocol = normalizeProtocolVersion(hello.protocolVersion);
  const localProtocol = expectedProtocolVersion();
  const compatibility = classifyProtocol(localProtocol, peerProtocol);
  if (compatibility === 'compatible') return null;
  return {
    compatibility,
    localProtocol,
    peerProtocol,
    peerVersion: typeof hello.bundleVersion === 'string' ? hello.bundleVersion : '',
    launchId: typeof hello.launchId === 'string' ? hello.launchId : '',
  };
}

export function sameProtocolMismatch(a: ProtocolMismatch | null, b: ProtocolMismatch | null): boolean {
  if (a === b) return true;
  if (a === null || b === null) return false;
  return (
    a.compatibility === b.compatibility
    && a.localProtocol === b.localProtocol
    && a.peerProtocol === b.peerProtocol
    && a.peerVersion === b.peerVersion
    && a.launchId === b.launchId
  );
}

/** Default error message for an RPC blocked locally by the protocol gate. */
export function protocolMismatchErrorMessage(mismatch: ProtocolMismatch): string {
  const version = mismatch.peerVersion ? ` (${mismatch.peerVersion})` : '';
  return mismatch.compatibility === 'peer-outdated'
    ? `This computer runs an older incompatible version of Agent Overflow${version}. Update Agent Overflow on that computer.`
    : `This computer runs a newer incompatible version of Agent Overflow${version}. Update or reload Agent Overflow here.`;
}
