import { describe, expect, it } from 'vitest';
import { transportBannerReason, type TransportBannerInput } from './transportBannerReason';

function input(overrides: Partial<TransportBannerInput>): TransportBannerInput {
  return {
    paired: false,
    status: 'connected',
    checking: false,
    resyncing: false,
    unreachableSettled: false,
    stalled: false,
    hasEverConnected: true,
    bootGraceExpired: true,
    notice: false,
    ...overrides,
  };
}

describe('transportBannerReason', () => {
  // Paired computers wait for the settle time AND foreground stall grace so a
  // phone waking from background gets a quiet reconnect window before flashing.
  it('shows nothing for a paired computer before both settle time and foreground stall', () => {
    const paired = { paired: true };
    expect(transportBannerReason(input({ ...paired, checking: true, stalled: true }))).toBeNull();
    expect(transportBannerReason(input({ ...paired, resyncing: true, stalled: true }))).toBeNull();
    for (const status of ['reconnecting', 'unauthorized', 'pairing-required', 'starting', 'disconnected'] as const) {
      expect(transportBannerReason(input({ ...paired, status })), status).toBeNull();
      expect(transportBannerReason(input({ ...paired, status, notice: true })), status).toBeNull();
      expect(transportBannerReason(input({ ...paired, status, unreachableSettled: true, stalled: false })), status).toBeNull();
    }
    expect(transportBannerReason(input({ ...paired, status: 'reconnecting', unreachableSettled: true, stalled: true }))).toBe('outage');
    expect(transportBannerReason(input({ ...paired, status: 'unauthorized', unreachableSettled: true, stalled: true }))).toBe('outage');
    expect(transportBannerReason(input({ ...paired, notice: true }))).toBe('notice');
  });

  it('suppresses transient home connection banners until stalled without progress', () => {
    // Transient checking, syncing, reconnecting, and disconnected stay quiet
    // until the foreground no-progress stall window expires.
    expect(transportBannerReason(input({ checking: true, stalled: false }))).toBeNull();
    expect(transportBannerReason(input({ resyncing: true, stalled: false }))).toBeNull();
    expect(transportBannerReason(input({ status: 'reconnecting', stalled: false }))).toBeNull();
    expect(transportBannerReason(input({ status: 'disconnected', stalled: false }))).toBeNull();

    // Once stalled, each transient state surfaces cleanly.
    expect(transportBannerReason(input({ checking: true, stalled: true }))).toBe('checking');
    expect(transportBannerReason(input({ resyncing: true, stalled: true }))).toBe('syncing');
    expect(transportBannerReason(input({ status: 'reconnecting', stalled: true }))).toBe('outage');
    expect(transportBannerReason(input({ status: 'disconnected', stalled: true }))).toBe('outage');

    // Terminal refusals, protocol mismatches, restart progress, and notices
    // still surface immediately without waiting for the stall window.
    expect(transportBannerReason(input({ status: 'unauthorized', stalled: false }))).toBe('outage');
    expect(transportBannerReason(input({ status: 'pairing-required', stalled: false }))).toBe('outage');
    expect(transportBannerReason(input({ protocolMismatch: true, stalled: false }))).toBe('protocol-mismatch');
    expect(transportBannerReason(input({ status: 'starting', hasEverConnected: true, stalled: false }))).toBe('outage');
    expect(transportBannerReason(input({ notice: true }))).toBe('notice');
    expect(transportBannerReason(input({}))).toBeNull();

    // A first connect waits out its boot grace; a first-boot start stays hidden.
    expect(transportBannerReason(input({ status: 'disconnected', hasEverConnected: false, bootGraceExpired: false }))).toBeNull();
    expect(transportBannerReason(input({ status: 'disconnected', hasEverConnected: false, bootGraceExpired: true }))).toBe('outage');
    expect(transportBannerReason(input({ status: 'starting', hasEverConnected: false }))).toBeNull();
  });
});
