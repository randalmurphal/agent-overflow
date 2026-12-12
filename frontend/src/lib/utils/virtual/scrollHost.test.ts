import { describe, expect, it } from 'vitest';
import type { ControlledVirtualizerScrollHost, StandaloneVirtualizerScrollHost } from './types';

type HostMember = Exclude<keyof ControlledVirtualizerScrollHost, 'kind'>;

// Every member of the handshake, checked both ways: a member added to the
// interface without a line here fails `pnpm run check`, as does a name here
// that the interface lacks.
const HOST_MEMBERS = [
  'connect',
  'applyScrollTarget',
  'onCompensation',
  'knownScrollTop',
  'liveScrollTopForMutation',
  'captureShiftMark',
  'readerInputRevision',
  'trackReadingAnchor',
] as const satisfies readonly HostMember[];
type ListedMember = (typeof HOST_MEMBERS)[number];
const membersListed: [HostMember] extends [ListedMember] ? true : false = true;

// A controlled host missing any one member is not a controlled host.
type OptionalMember = {
  [K in HostMember]: Omit<ControlledVirtualizerScrollHost, K> extends ControlledVirtualizerScrollHost
    ? K
    : never;
}[HostMember];
const noOptionalMember: [OptionalMember] extends [never] ? true : false = true;

describe('VirtualizerScrollHost', () => {
  it('requires every member of a controlled host', () => {
    expect(membersListed).toBe(true);
    expect(noOptionalMember).toBe(true);
    // @ts-expect-error a controlled host cannot omit trackReadingAnchor
    const halfWired: ControlledVirtualizerScrollHost = {
      kind: 'controlled',
      connect: () => () => {},
      applyScrollTarget: () => {},
      onCompensation: () => ({ status: 'declined', reason: 'detached' }),
      knownScrollTop: () => null,
      liveScrollTopForMutation: () => null,
      captureShiftMark: (preTop) => ({ preTop, clampDelta: 0, knownTopSeq: 0, knownAtMark: null }),
      readerInputRevision: () => 0,
    };
    expect(halfWired.kind).toBe('controlled');
  });

  it('rejects a compensation handler narrower than the delivered type', () => {
    const headSpliceOnly = (_change: { kind: 'head-splice'; delta: number; target: number }) =>
      'shift' as const;
    // @ts-expect-error onCompensation receives every EngineCompensation kind
    const handler: StandaloneVirtualizerScrollHost['onCompensation'] = headSpliceOnly;
    expect(handler).toBe(headSpliceOnly);
  });
});
