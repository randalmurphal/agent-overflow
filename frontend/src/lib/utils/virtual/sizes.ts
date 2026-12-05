// Prefix-sum size store for the timeline virtualizer: measured row sizes,
// lazily computed offsets behind a watermark, binary search, and
// locality-aware range computation.
//
// Portions derived from virtua (https://github.com/inokawa/virtua),
// Copyright (c) 2022 inokawa, MIT License — see VIRTUA_LICENSE in this
// directory. Ported from src/core/cache.ts at 0.49.1 with three changes:
//
//   - Unmeasured rows fall back to a per-index `estimate` function
//     (priors → kind table → flat default; utils/virtual/priors.ts)
//     instead of one flat default size, and the median-based
//     `estimateDefaultItemSize` is dropped — priors replace it.
//   - Head splices rebuild the offsets memo in one O(n+k) pass and keep
//     the watermark, instead of upstream's unshift-per-item (O(n·k))
//     plus full memo invalidation.
//   - Tail growth/shrink (`updateLength`) and head splices (`spliceHead`)
//     are separate entry points — the two have different compensation
//     semantics in the engine (tail changes never move content above the
//     viewport; head splices always do).
//
// Coordinates stay top-anchored prefix sums deliberately: the watermark
// (`min(index, watermark)` in setItemSize) makes tail mutations — the
// 60Hz streaming path — invalidate only the tail of the memo. Suffix sums
// would invert that cost onto the hot path (inventories validation
// note 1). Bottom-anchoring is engine/controller policy, not a coordinate
// system.

export const UNMEASURED = -1;

export interface SizeStore {
  length: number;
  /** Measured px per row; UNMEASURED until the row's RO delivers. */
  sizes: number[];
  /**
   * Committed effective size per row (measured size, or the estimate latched
   * on first use). Keeps memoized `offsets[]` and pre-mutation deltas coherent
   * even when the caller's `estimate` callback resolves against live state.
   */
  effectiveSizes: number[];
  /**
   * offsets[i] = top of row i; length+1 entries so offsets[length] is the
   * total size. Entries past the watermark are stale/UNMEASURED.
   */
  offsets: number[];
  /** Highest offsets index that is computed and valid (-1 = none). */
  offsetWatermark: number;
  /**
   * Fallback size for unmeasured rows not yet committed to `effectiveSizes`.
   * Consulted once per unmeasured row and latched so later changes to the
   * callback cannot diverge from already-memoized prefix sums.
   */
  estimate: (index: number) => number;
}

export const clamp = (value: number, minValue: number, maxValue: number): number =>
  Math.min(maxValue, Math.max(minValue, value));

export function initSizeStore(length: number, estimate: (index: number) => number): SizeStore {
  return {
    length,
    sizes: Array<number>(length).fill(UNMEASURED),
    effectiveSizes: Array<number>(length).fill(UNMEASURED),
    offsets: Array<number>(length + 1).fill(UNMEASURED),
    offsetWatermark: -1,
    estimate,
  };
}

/** A row outside the store has no size. Latches estimates on first read so
 * committed prefix sums and later measurements agree on the row's prior size. */
export function getItemSize(store: SizeStore, index: number): number {
  if (index < 0 || index >= store.length) return 0;
  const size = store.sizes[index];
  if (size !== UNMEASURED) return size;
  const latched = store.effectiveSizes[index];
  if (latched !== UNMEASURED) return latched;
  const estimated = store.estimate(index);
  store.effectiveSizes[index] = estimated;
  return estimated;
}

export function isMeasured(store: SizeStore, index: number): boolean {
  return index >= 0 && index < store.length && store.sizes[index] !== UNMEASURED;
}

/** Returns true when this is the row's first measurement. */
export function setItemSize(store: SizeStore, index: number, size: number): boolean {
  const isInitialMeasurement = store.sizes[index] === UNMEASURED;
  store.sizes[index] = size;
  store.effectiveSizes[index] = size;
  // Offsets at or below `index` are unaffected; everything after is stale.
  store.offsetWatermark = Math.min(index, store.offsetWatermark);
  return isInitialMeasurement;
}

/**
 * Top of row `index`. An index at or past `length` reads the total size and
 * a negative one reads 0, so the memo and its watermark never extend past
 * `length`: an entry planted beyond the end would be trusted after the next
 * tail growth (`updateLength` keeps a watermark below the new length).
 */
export function getItemOffset(store: SizeStore, index: number): number {
  if (!Number.isInteger(index)) {
    throw new RangeError(`size store: row index ${index} is not an integer`);
  }
  if (!store.length) return 0;
  index = clamp(index, 0, store.length);
  if (store.offsetWatermark >= index) {
    return store.offsets[index];
  }
  if (store.offsetWatermark < 0) {
    // First offset must be 0 to avoid returning NaN, which can cause
    // infinite rerender (virtua #160).
    store.offsets[0] = 0;
    store.offsetWatermark = 0;
  }
  let i = store.offsetWatermark;
  let top = store.offsets[i];
  while (i < index) {
    top += getItemSize(store, i);
    store.offsets[++i] = top;
  }
  store.offsetWatermark = index;
  return top;
}

/** Total content height. offsets[length] via the same memo. */
export function getTotalSize(store: SizeStore): number {
  return getItemOffset(store, store.length);
}

/**
 * Finds the index of the row whose computed offset is closest to (at or
 * before) the given offset. Binary search over the lazily-filled memo.
 */
export function findIndex(
  store: SizeStore,
  offset: number,
  low: number = 0,
  high: number = store.length - 1,
): number {
  let found = low;
  while (low <= high) {
    const mid = Math.floor((low + high) / 2);
    if (getItemOffset(store, mid) <= offset) {
      found = mid;
      low = mid + 1;
    } else {
      high = mid - 1;
    }
  }
  return clamp(found, 0, store.length - 1);
}

/**
 * Rows overlapping [startOffset, endOffset], searched from the previous
 * start index for locality (steady scrolling touches a handful of rows).
 */
export function computeRange(
  store: SizeStore,
  startOffset: number,
  endOffset: number,
  prevStartIndex: number,
): [startIndex: number, endIndex: number] {
  // Clamp because prevStartIndex may exceed the limit when rows decreased
  // a lot after scrolling.
  prevStartIndex = Math.min(prevStartIndex, store.length - 1);

  if (getItemOffset(store, prevStartIndex) <= startOffset) {
    // Search forward: start <= end, prevStartIndex <= start.
    const end = findIndex(store, endOffset, prevStartIndex);
    return [findIndex(store, startOffset, prevStartIndex, end), end];
  }
  // Search backward: start <= end, start <= prevStartIndex.
  const start = findIndex(store, startOffset, undefined, prevStartIndex);
  return [start, findIndex(store, endOffset, start)];
}

/**
 * Measured sizes only (UNMEASURED where the row never measured) — the
 * per-thread priors persistence payload (utils/virtual/priors.ts).
 */
export function takeSizeSnapshot(store: SizeStore): number[] {
  return store.sizes.slice();
}

/**
 * Tail growth/shrink to `length`. Returns the total-size delta (estimates
 * for unmeasured rows). Head changes go through spliceHead instead.
 */
export function updateLength(store: SizeStore, length: number): number {
  const diff = length - store.length;
  const oldLength = store.length;
  store.offsetWatermark = Math.min(length - 1, store.offsetWatermark);

  if (diff > 0) {
    store.length = length;
    let added = 0;
    for (let i = oldLength; i < length; i++) {
      const estimated = store.estimate(i);
      store.sizes.push(UNMEASURED);
      store.effectiveSizes.push(estimated);
      store.offsets.push(UNMEASURED);
      added += estimated;
    }
    return added;
  }

  let removed = 0;
  for (let i = length; i < oldLength; i++) {
    removed += getItemSize(store, i);
  }
  store.length = length;
  store.sizes.splice(diff);
  store.effectiveSizes.splice(diff);
  store.offsets.splice(diff);
  return -removed;
}

/**
 * Keyed remap: row identities moved to new positions (a same-length
 * reorder, a mid-list insert/removal, or any combination the head/tail
 * entry points can't express). `prevIndexByNewIndex[i]` is the row's
 * pre-change index, or -1 for a key that wasn't present before.
 *
 * Measured sizes travel WITH their rows. This matters because a moved
 * row keeps its DOM size, so no ResizeObserver delivery follows the move
 * — a position-keyed stale entry would never self-correct and rows below
 * the move point would render at wrong offsets (overlap) until an
 * unrelated resize. Rows whose key is new come in UNMEASURED.
 *
 * Offsets up to the first changed index stay memoized (they depend only
 * on the identity-mapped prefix). Returns true when anything changed.
 */
export function remapSizes(store: SizeStore, prevIndexByNewIndex: readonly number[]): boolean {
  const oldLength = store.length;
  const newLength = prevIndexByNewIndex.length;

  let firstChanged = -1;
  for (let i = 0; i < newLength; i++) {
    if (prevIndexByNewIndex[i] !== i) {
      firstChanged = i;
      break;
    }
  }
  if (firstChanged === -1) {
    if (newLength === oldLength) return false;
    // Identity prefix with a pure length change: the tail entry point
    // would also work, but handle it so callers don't need to split.
    firstChanged = Math.min(newLength, oldLength);
  }

  const oldSizes = store.sizes;
  const oldEffective = store.effectiveSizes;
  const sizes = Array<number>(newLength);
  const effectiveSizes = Array<number>(newLength);
  for (let i = 0; i < newLength; i++) {
    const prev = prevIndexByNewIndex[i];
    if (prev >= 0 && prev < oldLength) {
      sizes[i] = oldSizes[prev];
      effectiveSizes[i] = oldEffective[prev];
    } else {
      sizes[i] = UNMEASURED;
      effectiveSizes[i] = UNMEASURED;
    }
  }

  const offsets = Array<number>(newLength + 1).fill(UNMEASURED);
  const keepWatermark = Math.min(store.offsetWatermark, firstChanged);
  for (let i = 0; i <= keepWatermark; i++) {
    offsets[i] = store.offsets[i];
  }

  store.length = newLength;
  store.sizes = sizes;
  store.effectiveSizes = effectiveSizes;
  store.offsets = offsets;
  store.offsetWatermark = keepWatermark;
  return true;
}

/**
 * Insert (`count > 0`) or remove (`count < 0`) rows at the head. Returns
 * the total-size delta: +sum of inserted estimates, or −sum of removed
 * sizes/estimates.
 *
 * A prepend consults `estimate` for the NEW head indices [0, count); a
 * removal consults the REMOVED pre-splice indices. Neither needs an
 * ordering contract with the caller: `RowEstimate.at` (utils/virtual/priors.ts)
 * resolves per-row against live data — a content signature, not a
 * position — so there is no index-keyed estimate state left to remap
 * across the splice.
 */
export function spliceHead(store: SizeStore, count: number): number {
  if (count === 0) return 0;
  return count > 0 ? prependHead(store, count) : removeHead(store, -count);
}

function prependHead(store: SizeStore, count: number): number {
  const oldOffsets = store.offsets;
  const oldWatermark = store.offsetWatermark;
  store.length += count;
  store.sizes = Array<number>(count).fill(UNMEASURED).concat(store.sizes);

  // Rebuild the memo in one pass instead of discarding it: the new head
  // rows are estimate-sized prefix entries, and every previously computed
  // offset shifts by exactly their sum.
  const headEffective = Array<number>(count);
  const offsets = Array<number>(store.length + 1).fill(UNMEASURED);
  let top = 0;
  for (let i = 0; i < count; i++) {
    offsets[i] = top;
    const estimated = store.estimate(i);
    headEffective[i] = estimated;
    top += estimated;
  }
  store.effectiveSizes = headEffective.concat(store.effectiveSizes);
  offsets[count] = top; // old offsets[0] was 0 by definition
  for (let i = 1; i <= oldWatermark; i++) {
    offsets[count + i] = oldOffsets[i] + top;
  }
  store.offsets = offsets;
  store.offsetWatermark = Math.max(count, oldWatermark + count);
  return top;
}

function removeHead(store: SizeStore, count: number): number {
  count = Math.min(count, store.length);

  if (store.offsetWatermark >= count) {
    // The memo already knows the removed prefix's exact extent; shift the
    // surviving entries down by it and keep the watermark.
    const removedSize = store.offsets[count];
    const oldOffsets = store.offsets;
    const newWatermark = store.offsetWatermark - count;
    store.length -= count;
    store.sizes = store.sizes.slice(count);
    store.effectiveSizes = store.effectiveSizes.slice(count);
    const offsets = Array<number>(store.length + 1).fill(UNMEASURED);
    for (let i = 0; i <= newWatermark; i++) {
      offsets[i] = oldOffsets[i + count] - removedSize;
    }
    store.offsets = offsets;
    store.offsetWatermark = newWatermark;
    return -removedSize;
  }

  // Watermark inside the removed prefix: sum the removed rows directly and
  // drop the memo.
  let removedSize = 0;
  for (let i = 0; i < count; i++) {
    removedSize += getItemSize(store, i);
  }
  store.length -= count;
  store.sizes = store.sizes.slice(count);
  store.effectiveSizes = store.effectiveSizes.slice(count);
  store.offsets = Array<number>(store.length + 1).fill(UNMEASURED);
  store.offsetWatermark = -1;
  return -removedSize;
}
