import { describe, expect, it } from 'vitest';
import { projectVirtualPlane, type VirtualPlaneState } from './plane';

describe('projectVirtualPlane', () => {
  const empty: VirtualPlaneState<string> = { anchorKey: null, localOffsets: new Map() };

  it('bounds the plane to the mounted range', () => {
    const projected = projectVirtualPlane([
      { key: 'b', offset: 40, size: 60 },
      { key: 'c', offset: 100, size: 80 },
    ], empty, false);
    expect(projected.geometry).toEqual({ origin: 40, size: 140 });
    expect([...projected.localOffsets]).toEqual([['b', 0], ['c', 60]]);
  });

  it('returns an empty origin for an empty range', () => {
    expect(projectVirtualPlane([], empty, false).geometry).toEqual({ origin: 0, size: 0 });
  });

  it('keeps the last surviving row local across a structural head shift', () => {
    const before = projectVirtualPlane([
      { key: 'a', offset: 4700, size: 100 },
      { key: 'tail', offset: 5900, size: 100 },
    ], empty, false);
    const after = projectVirtualPlane([
      { key: 'b', offset: 2600, size: 100 },
      { key: 'tail', offset: 3900, size: 100 },
      { key: 'new', offset: 4000, size: 100 },
    ], before, true);

    expect(before.localOffsets.get('tail')).toBe(1200);
    expect(after.localOffsets.get('tail')).toBe(1200);
    expect(after.geometry.origin).toBe(2700);
    expect(after.anchorKey).toBe('tail');
  });

  it('rebases after the retained anchor leaves the mounted window', () => {
    const retained: VirtualPlaneState<string> = {
      anchorKey: 'old',
      localOffsets: new Map([['old', 1200]]),
    };
    const after = projectVirtualPlane([
      { key: 'new-a', offset: 200, size: 100 },
      { key: 'new-b', offset: 300, size: 100 },
    ], retained, false);

    expect(after.anchorKey).toBeNull();
    expect(after.geometry).toEqual({ origin: 200, size: 200 });
  });

  it('keeps plane origin and surviving row local offsets unchanged across ordinary scrolling', () => {
    const first = projectVirtualPlane([
      { key: 'a', offset: 1000, size: 100 },
      { key: 'b', offset: 1100, size: 100 },
      { key: 'c', offset: 1200, size: 100 },
    ], empty, false);
    // Scroll down past row 'a' and mount row 'd': surviving rows 'b' and 'c'
    // must keep their exact local coordinates instead of rewriting every row.
    const scrolledDown = projectVirtualPlane([
      { key: 'b', offset: 1100, size: 100 },
      { key: 'c', offset: 1200, size: 100 },
      { key: 'd', offset: 1300, size: 100 },
    ], first, false);

    expect(scrolledDown.geometry.origin).toBe(1000);
    expect(scrolledDown.localOffsets.get('b')).toBe(first.localOffsets.get('b'));
    expect(scrolledDown.localOffsets.get('c')).toBe(first.localOffsets.get('c'));
    expect(scrolledDown.localOffsets.get('d')).toBe(300);
  });

  it('absorbs above-viewport measurement shifts into plane origin without moving surviving rows', () => {
    const before = projectVirtualPlane([
      { key: 'b', offset: 1100, size: 100 },
      { key: 'c', offset: 1200, size: 100 },
    ], empty, false);
    // An unmeasured row above the viewport grew +240px, shifting b & c down.
    const after = projectVirtualPlane([
      { key: 'a', offset: 1000, size: 340 },
      { key: 'b', offset: 1340, size: 100 },
      { key: 'c', offset: 1440, size: 100 },
    ], before, false);

    expect(after.geometry.origin).toBe(1340);
    expect(after.localOffsets.get('b')).toBe(before.localOffsets.get('b'));
    expect(after.localOffsets.get('c')).toBe(before.localOffsets.get('c'));
    expect(after.localOffsets.get('a')).toBe(-340);
  });

  it('rebases once ordinary scrolling drifts beyond the bounded local span', () => {
    let state = projectVirtualPlane([
      { key: 'k0', offset: 0, size: 100 },
      { key: 'k1', offset: 100, size: 100 },
    ], empty, false);
    state = projectVirtualPlane([
      { key: 'k1', offset: 100, size: 100 },
      { key: 'kfar', offset: 40_000, size: 100 },
    ], state, false);

    expect(state.geometry.origin).toBe(100);
    expect(state.localOffsets.get('k1')).toBe(0);
  });

  it('stays rebase-free while scrolling up inside totalSize and rebases if totalSize shrinks below origin', () => {
    // Scroll down near 10_000 on an 11_000px list, then walk up past origin
    // 10_000 while totalSize remains 11_000: the plane must keep origin 10_000
    // so surviving rows do not rewrite style:top every viewport.
    let state = projectVirtualPlane([
      { key: 'k10', offset: 10_000, size: 500 },
      { key: 'k11', offset: 10_500, size: 500 },
    ], empty, false, 11_000);
    state = projectVirtualPlane([
      { key: 'k9', offset: 9_000, size: 500 },
      { key: 'k10', offset: 10_000, size: 500 },
    ], state, false, 11_000);
    state = projectVirtualPlane([
      { key: 'k8', offset: 8_000, size: 500 },
      { key: 'k9', offset: 9_000, size: 500 },
    ], state, false, 11_000);

    expect(state.geometry.origin).toBe(10_000);
    expect(state.geometry.size).toBe(0);
    expect(state.localOffsets.get('k9')).toBe(-1_000);

    // If the list now shrinks to 9_500px (< origin 10_000), the plane MUST
    // rebase so the zero-height plane box never sits past totalSize and
    // expands scrollHeight with a blank void.
    const shrunk = projectVirtualPlane([
      { key: 'k8', offset: 8_000, size: 500 },
      { key: 'k9', offset: 9_000, size: 500 },
    ], state, false, 9_500);

    expect(shrunk.geometry.origin).toBe(8_000);
    expect(shrunk.geometry.origin + shrunk.geometry.size).toBe(9_500);
  });

  it('keeps rows above a growing mid-window row stationary instead of rewriting them', () => {
    const before = projectVirtualPlane([
      { key: 'above', offset: 1_000, size: 200 },
      { key: 'streaming', offset: 1_200, size: 100 },
      { key: 'queued', offset: 1_300, size: 60 },
    ], empty, false, 1_360);
    // Streaming row grows by 40px, pushing the trailing queued row down.
    const after = projectVirtualPlane([
      { key: 'above', offset: 1_000, size: 200 },
      { key: 'streaming', offset: 1_200, size: 140 },
      { key: 'queued', offset: 1_340, size: 60 },
    ], before, false, 1_400);

    expect(after.geometry.origin).toBe(1_000);
    expect(after.localOffsets.get('above')).toBe(before.localOffsets.get('above'));
    expect(after.localOffsets.get('streaming')).toBe(before.localOffsets.get('streaming'));
    expect(after.localOffsets.get('queued')).toBe(340);
  });

  it('absorbs top-row scroll-up remeasurement into plane.origin so visible rows stay stationary', () => {
    const before = projectVirtualPlane([
      { key: 'entering', offset: 5_000, size: 100 },
      { key: 'vis1', offset: 5_100, size: 200 },
      { key: 'vis2', offset: 5_300, size: 200 },
      { key: 'vis3', offset: 5_500, size: 200 },
    ], empty, false, 10_000);
    // Top row remeasures +35px taller, shifting every visible row down +35px.
    const after = projectVirtualPlane([
      { key: 'entering', offset: 5_000, size: 135 },
      { key: 'vis1', offset: 5_135, size: 200 },
      { key: 'vis2', offset: 5_335, size: 200 },
      { key: 'vis3', offset: 5_535, size: 200 },
    ], before, false, 10_035);

    expect(after.geometry.origin).toBe(5_035);
    expect(after.localOffsets.get('vis1')).toBe(before.localOffsets.get('vis1'));
    expect(after.localOffsets.get('vis2')).toBe(before.localOffsets.get('vis2'));
    expect(after.localOffsets.get('vis3')).toBe(before.localOffsets.get('vis3'));
    expect(after.localOffsets.get('entering')).toBe(-35);
  });
});
