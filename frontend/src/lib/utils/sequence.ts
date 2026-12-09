// A counter whose numbers are never handed out twice in a page's life. A
// store's reset does not restart one: a number taken before the reset must
// never match one taken after it, so it lives outside the store.

export interface Sequence {
  /** The last number handed out, 0 before the first. */
  readonly current: number;
  /** Hands out the next number. */
  next(): number;
}

export function createSequence(): Sequence {
  let current = 0;
  return {
    get current() {
      return current;
    },
    next: () => ++current,
  };
}
