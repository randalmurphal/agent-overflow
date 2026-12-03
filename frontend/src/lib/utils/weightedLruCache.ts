// Insertion-ordered Map weighted-LRU cache bounded by entry count and weight
// (typically UTF-16 char or estimated byte budget). Centralizes eviction,
// recency bumping, weight accounting and idle trimming across renderer caches.

export interface WeightedLruCacheOptions<K, V> {
  /** Maximum resident entries. Defaults to Infinity (weight-only cap). */
  readonly maxEntries?: number;
  /** Maximum total weight across resident entries. */
  readonly maxWeight: number;
  /** Maximum weight of a single cached entry. Defaults to `maxWeight`.
   *  Ignored when `keepAtLeastOne` is true. */
  readonly maxEntryWeight?: number;
  /** Keep the most recently inserted entry even when its weight exceeds
   *  `maxWeight` so a single large entry still caches until replaced. */
  readonly keepAtLeastOne?: boolean;
  /** Non-negative entry weight, evaluated once on `set`. */
  readonly weightOf: (key: K, value: V) => number;
}

export interface WeightedLruTrimOptions<K, V> {
  readonly maxEntries?: number;
  readonly maxWeight?: number;
  /** Entries for which `keep` returns true are skipped during trim. */
  readonly keep?: (key: K, value: V) => boolean;
}

export interface WeightedLruCache<K, V> {
  /** Read and mark as most-recently-used. Returns undefined on miss. */
  get(key: K): V | undefined;
  /** Read without updating recency. Returns undefined on miss. */
  peek(key: K): V | undefined;
  has(key: K): boolean;
  /** Insert or replace `key` at the MRU position. Returns false if the entry
   *  exceeded `maxEntryWeight` and was skipped (any prior entry for `key` is
   *  still removed so stale data cannot linger). */
  set(key: K, value: V): boolean;
  delete(key: K): boolean;
  /** Remove every entry matching `predicate` without allocating a key snapshot. */
  deleteWhere(predicate: (key: K, value: V) => boolean): void;
  /** Evict oldest entries down to the given limits (defaulting to current caps). */
  trimTo(limits: WeightedLruTrimOptions<K, V>): void;
  clear(): void;
  keys(): IterableIterator<K>;
  readonly size: number;
  readonly weight: number;
}

interface StoredEntry<V> {
  readonly value: V;
  readonly weight: number;
}

export function createWeightedLruCache<K, V>(
  options: WeightedLruCacheOptions<K, V>,
): WeightedLruCache<K, V> {
  const maxEntries = Math.max(0, options.maxEntries ?? Number.POSITIVE_INFINITY);
  const maxWeight = Math.max(0, options.maxWeight);
  const maxEntryWeight = Math.max(0, options.maxEntryWeight ?? maxWeight);
  const keepAtLeastOne = options.keepAtLeastOne === true;
  const entries = new Map<K, StoredEntry<V>>();
  let totalWeight = 0;

  function evictTo(
    entryLimit: number,
    weightLimit: number,
    minEntries: number,
    keep?: (key: K, value: V) => boolean,
  ): void {
    for (const [key, entry] of entries) {
      if (entries.size <= entryLimit && (totalWeight <= weightLimit || entries.size <= minEntries)) {
        break;
      }
      if (keep?.(key, entry.value)) continue;
      entries.delete(key);
      totalWeight -= entry.weight;
    }
  }

  return {
    get(key) {
      const entry = entries.get(key);
      if (entry === undefined) return undefined;
      entries.delete(key);
      entries.set(key, entry);
      return entry.value;
    },

    peek(key) {
      return entries.get(key)?.value;
    },

    has(key) {
      return entries.has(key);
    },

    set(key, value) {
      const existing = entries.get(key);
      if (existing !== undefined) {
        entries.delete(key);
        totalWeight -= existing.weight;
      }
      const weight = Math.max(0, options.weightOf(key, value));
      if (!keepAtLeastOne && weight > maxEntryWeight) {
        return false;
      }
      entries.set(key, { value, weight });
      totalWeight += weight;
      evictTo(maxEntries, maxWeight, keepAtLeastOne ? 1 : 0);
      return true;
    },

    delete(key) {
      const existing = entries.get(key);
      if (existing === undefined) return false;
      entries.delete(key);
      totalWeight -= existing.weight;
      return true;
    },

    deleteWhere(predicate) {
      for (const [key, entry] of entries) {
        if (!predicate(key, entry.value)) continue;
        entries.delete(key);
        totalWeight -= entry.weight;
      }
    },

    trimTo(limits) {
      const entryLimit = Math.max(0, limits.maxEntries ?? maxEntries);
      const weightLimit = Math.max(0, limits.maxWeight ?? maxWeight);
      evictTo(entryLimit, weightLimit, 0, limits.keep);
    },

    clear() {
      entries.clear();
      totalWeight = 0;
    },

    keys() {
      return entries.keys();
    },

    get size() {
      return entries.size;
    },

    get weight() {
      return totalWeight;
    },
  };
}
