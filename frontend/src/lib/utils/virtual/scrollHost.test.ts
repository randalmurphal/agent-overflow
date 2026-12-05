import { describe, expect, it } from 'vitest';
import {
  standaloneScrollHost,
  type ControlledVirtualizerScrollHost,
  type VirtualizerScrollHostMethods,
} from './types';

type HostMember = keyof VirtualizerScrollHostMethods;

// Every member of the handshake, checked both ways: a member added to the
// interface without a line here fails `pnpm run check`, as does a name here
// that the interface lacks.
const HOST_MEMBERS = [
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
      applyScrollTarget: () => {},
      onCompensation: () => {},
      knownScrollTop: () => null,
      liveScrollTopForMutation: () => null,
      captureShiftMark: () => ({ clampDelta: 0, knownTopSeq: 0, knownAtMark: null }),
      readerInputRevision: () => 0,
    };
    expect(halfWired.kind).toBe('controlled');
  });

  it('rejects a compensation handler narrower than the delivered type', () => {
    const headSpliceOnly = (compensation: { kind: 'head-splice'; delta: number; target: number }) =>
      compensation.delta;
    // @ts-expect-error onCompensation receives every EngineCompensation kind
    const host = standaloneScrollHost(() => {}, { onCompensation: headSpliceOnly });
    expect(host.onCompensation).toBe(headSpliceOnly);
  });

  it('builds a standalone host from a writer and optional overrides', () => {
    const writes: number[] = [];
    const bare = standaloneScrollHost((top) => writes.push(top));
    expect(bare.kind).toBe('standalone');
    bare.applyScrollTarget(40);
    expect(writes).toEqual([40]);
    for (const member of HOST_MEMBERS) {
      if (member !== 'applyScrollTarget') expect(bare[member]).toBeUndefined();
    }

    const trackReadingAnchor = () => false;
    const readerInputRevision = () => 3;
    const overridden = standaloneScrollHost(() => {}, { trackReadingAnchor, readerInputRevision });
    expect(overridden.trackReadingAnchor).toBe(trackReadingAnchor);
    expect(overridden.readerInputRevision).toBe(readerInputRevision);
    expect(overridden.onCompensation).toBeUndefined();
  });
});
