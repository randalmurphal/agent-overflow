export interface VirtualPlaneGeometry {
  /** Global content-space offset of the mounted plane. */
  origin: number;
  /** Local extent below the origin. Rows prepended while an anchor is held
   * may temporarily paint into the plane's visible negative overflow. */
  size: number;
}

export interface GlobalPlaneRow<Key> {
  key: Key;
  offset: number;
  size: number;
}

export interface VirtualPlaneState<Key> {
  anchorKey: Key | null;
  localOffsets: ReadonlyMap<Key, number>;
}

export interface VirtualPlaneProjection<Key> {
  geometry: VirtualPlaneGeometry;
  anchorKey: Key | null;
  localOffsets: ReadonlyMap<Key, number>;
}

// Maximum local span a stationary plane may retain before rebasing around
// the current window. Large enough to absorb tens of viewports of ordinary
// scrolling or tail streaming with zero plane-origin moves and zero row
// style:top rewrites, while keeping local coordinates far from browser layout
// coordinate ceilings and avoiding content-sized planes on huge lists.
const MAX_PLANE_NEGATIVE_OFFSET_PX = 16_384;
const MAX_PLANE_POSITIVE_EXTENT_PX = 32_768;

/**
 * Projects global engine rows into one mounted paint plane.
 *
 * Keeps surviving mounted rows at their existing local coordinates across
 * ordinary scrolling, tail streaming, above-viewport measurements, and
 * structural head/keyed shifts: the plane origin absorbs global shifts so
 * surviving VirtualRow elements do not rewrite `style:top` on every scroll
 * boundary. Rebases around `rows[0].offset` only on an empty/disjoint jump
 * or once scrolling has drifted far past the retained local span.
 */
export function projectVirtualPlane<Key>(
  rows: readonly GlobalPlaneRow<Key>[],
  previous: VirtualPlaneState<Key>,
  captureSurvivor: boolean,
  totalSize?: number,
): VirtualPlaneProjection<Key> {
  if (rows.length === 0) {
    return {
      geometry: { origin: 0, size: 0 },
      anchorKey: null,
      localOffsets: new Map(),
    };
  }

  let anchorKey = previous.anchorKey;
  let anchor = anchorKey === null ? undefined : rows.find((row) => row.key === anchorKey);
  let anchorLocal = anchorKey === null ? undefined : previous.localOffsets.get(anchorKey);

  if (captureSurvivor) {
    for (let index = rows.length - 1; index >= 0; index--) {
      const candidate = rows[index];
      const local = previous.localOffsets.get(candidate.key);
      if (local === undefined) continue;
      anchorKey = candidate.key;
      anchor = candidate;
      anchorLocal = local;
      break;
    }
  }

  if (!anchor || anchorLocal === undefined) {
    anchorKey = null;
    anchor = undefined;
    anchorLocal = undefined;
  }

  // Keep every mounted row inside the bounded local span, and keep the plane
  // origin at or above the end of the full list (`totalSize`) so scrolling up
  // in a stable-length list stays rebase-free while shrinking the list below
  // the retained origin rebases immediately instead of expanding `scrollHeight`
  // with a blank void.
  const maxOrigin =
    totalSize !== undefined && Number.isFinite(totalSize)
      ? Math.max(0, totalSize)
      : undefined;

  let minGlobalOffset = Number.POSITIVE_INFINITY;
  let maxGlobalEnd = Number.NEGATIVE_INFINITY;
  for (const row of rows) {
    if (row.offset < minGlobalOffset) minGlobalOffset = row.offset;
    const end = row.offset + row.size;
    if (end > maxGlobalEnd) maxGlobalEnd = end;
  }

  function originFits(candidateOrigin: number): boolean {
    if (maxOrigin !== undefined && candidateOrigin > maxOrigin) return false;
    return (
      minGlobalOffset - candidateOrigin >= -MAX_PLANE_NEGATIVE_OFFSET_PX &&
      maxGlobalEnd - candidateOrigin <= MAX_PLANE_POSITIVE_EXTENT_PX
    );
  }

  let origin: number;
  if (anchor && anchorLocal !== undefined) {
    const candidate = anchor.offset - anchorLocal;
    if (originFits(candidate)) {
      origin = candidate;
    } else {
      anchorKey = null;
      origin = rows[0].offset;
    }
  } else {
    // Preserve local coordinates across ordinary scroll/streaming/remeasure
    // updates by picking the surviving-row origin that keeps the MOST mounted
    // rows stationary (fast-pathing when every survivor agrees, and breaking
    // ties in favor of earlier/upper rows so mid-window expansion keeps rows
    // above stationary while scroll-up top remeasurements keep the visible
    // viewport rows stationary).
    let chosenOrigin: number | undefined;
    if (previous.localOffsets.size > 0) {
      let firstOrigin: number | undefined;
      let unanimous = true;
      for (let index = 0; index < rows.length; index++) {
        const candidate = rows[index];
        const local = previous.localOffsets.get(candidate.key);
        if (local === undefined) continue;
        const candidateOrigin = candidate.offset - local;
        if (firstOrigin === undefined) {
          firstOrigin = candidateOrigin;
        } else if (candidateOrigin !== firstOrigin) {
          unanimous = false;
          break;
        }
      }
      if (firstOrigin !== undefined) {
        if (unanimous) {
          if (originFits(firstOrigin)) chosenOrigin = firstOrigin;
        } else {
          const votes = new Map<number, number>();
          for (let index = 0; index < rows.length; index++) {
            const candidate = rows[index];
            const local = previous.localOffsets.get(candidate.key);
            if (local === undefined) continue;
            const candidateOrigin = candidate.offset - local;
            votes.set(candidateOrigin, (votes.get(candidateOrigin) ?? 0) + 1);
          }
          let bestCount = 0;
          for (const [candidateOrigin, count] of votes) {
            if (count > bestCount && originFits(candidateOrigin)) {
              bestCount = count;
              chosenOrigin = candidateOrigin;
            }
          }
        }
      }
    }
    origin = chosenOrigin !== undefined ? chosenOrigin : rows[0].offset;
  }

  const localOffsets = new Map<Key, number>();
  let size = 0;
  for (const row of rows) {
    const local = row.offset - origin;
    localOffsets.set(row.key, local);
    size = Math.max(size, local + row.size);
  }
  return {
    geometry: { origin, size: Math.max(0, size) },
    anchorKey,
    localOffsets,
  };
}
