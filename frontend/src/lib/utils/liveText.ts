// Text accumulated from streaming reveals. A reveal delta is often a slice
// of the smoother's received text, which keeps that whole string alive while
// the slice lives; an accumulation holds detached copies instead.
//
// LiveTextWindow is the end of a streaming reasoning-tail row's revealed
// text. The collapsed row shows the last lines of that text through
// TailClampedText, which lays out only a window of it. The window cuts only
// just after a '\n', keeping the characters and the lines the clamp's own
// cuts keep (TAIL_WINDOW_KEEP_LINES), so it stays bounded while the text
// keeps containing newlines and never starts below the clamp's cut; a
// stretch without one stays in the window whole, and text with none at all
// is the whole text. Appends detach only the incoming delta rather than
// copying the whole window every frame; recutting detaches the kept suffix so
// the dropped prefix is released.
// The smoother keeps the whole text, and the registry retains it again once
// the row settles (stores/threadRevealSmoothers.ts).

import { TAIL_WINDOW_CAP_CHARS, TAIL_WINDOW_KEEP_LINES, newlineCutOffset } from './tailWindow';

// V8 creates a SlicedString only for slices of 13+ UTF-16 code units; shorter
// slices are already standalone copies.
const SLICED_STRING_MIN_CHARS = 13;

// Block size for amortized coalescing in LiveTextBuffer so long streams keep
// O(1) per-append cost without accumulating thousands of tiny string headers.
const LIVE_BUFFER_BLOCK_CHARS = 4096;

/**
 * Return a standalone copy of `text` that cannot pin a larger SlicedString
 * backing buffer (e.g. a smoother's received text).
 */
export function copyDetached(text: string): string {
  if (text.length < SLICED_STRING_MIN_CHARS) return text;
  return [text.slice(0, 1), text.slice(1)].join('');
}

/**
 * `text + delta` as a flat string that holds only its own characters once
 * `text` is non-empty: join copies both, where `+` would keep `delta`, and
 * whatever it was sliced from, alive for as long as the result lives.
 * For repeated streaming appends, prefer `LiveTextBuffer` or `LiveTextWindow`
 * so per-frame work stays O(1) amortized instead of copying the full prefix.
 */
export function appendCopied(text: string, delta: string): string {
  return text === '' ? copyDetached(delta) : [text, delta].join('');
}

/**
 * Amortized append-only buffer for long streaming text (such as an expanded
 * thinking payload's live suffix). Detaches each incoming delta once,
 * coalesces into 4 KB flat blocks to bound V8 string-header / ConsString
 * overhead, and exposes the full string in O(1) per read without quadratic
 * re-copying.
 */
export class LiveTextBuffer {
  private blocksHead = '';
  private tail = '';
  private totalLength = 0;

  get length(): number {
    return this.totalLength;
  }

  append(delta: string): string {
    if (delta === '') return this.toString();
    const detached = copyDetached(delta);
    this.tail = this.tail === '' ? detached : this.tail + detached;
    this.totalLength += detached.length;
    if (this.tail.length >= LIVE_BUFFER_BLOCK_CHARS) {
      const flatBlock = copyDetached(this.tail);
      this.blocksHead = this.blocksHead === '' ? flatBlock : this.blocksHead + flatBlock;
      this.tail = '';
    }
    return this.toString();
  }

  toString(): string {
    if (this.blocksHead === '') return this.tail;
    if (this.tail === '') return this.blocksHead;
    return this.blocksHead + this.tail;
  }

  clear(): void {
    this.blocksHead = '';
    this.tail = '';
    this.totalLength = 0;
  }
}

/** A suffix of a text and where it starts. */
export interface TextWindow {
  /** The text from `start` to its end. */
  readonly text: string;
  /** Offset of `text` in the whole text: 0, or just after a '\n'. */
  readonly start: number;
}

/**
 * Characters a cut keeps. Twice TailClampedText's layout window, so the
 * window starts above the text the clamp renders and moving it leaves the
 * rendered text unchanged. A cut also keeps TAIL_WINDOW_KEEP_LINES
 * newlines the clamp lays out (those before the last non-whitespace
 * character: it trims the end), the rows the clamp plus a pending line
 * slide can show. The characters alone are no bound on rows, since an
 * unbroken token is one row however long it is.
 */
export const LIVE_WINDOW_KEEP_CHARS = 2 * TAIL_WINDOW_CAP_CHARS;

/** Length at which the window looks for a cut: half the keep length past it. */
export const LIVE_WINDOW_RECUT_CHARS = LIVE_WINDOW_KEEP_CHARS * 3 / 2;

/**
 * An appendable window over a growing text. It starts at 0 or just after a
 * '\n', where wrapping restarts, so a clamp that renders it from its start
 * breaks lines exactly as it would in the whole text.
 */
export class LiveTextWindow {
  private text: string;
  // Uncompacted suffix appended since the last block flush or recut, bounded
  // to LIVE_BUFFER_BLOCK_CHARS so repeated small deltas never copy the whole
  // 24 KB window per frame and never build a deep ConsString chain.
  private pendingTail = '';
  private start = 0;
  // `text` has no '\n' before this offset: the last scan found none there,
  // or a cut dropped them.
  private scannedTo = 0;
  // End of the text the clamp lays out: just after its last non-whitespace
  // character (`text.trimEnd().length`), tracked from each delta's end.
  private laidOut = 0;
  // Offsets in `text` of the last TAIL_WINDOW_KEEP_LINES + 1 newlines
  // before `laidOut`, ascending, noted as text arrives: a cut may go no
  // further than just after the first of them, which leaves the rest, all
  // laid out, after it. Newlines at or past `laidOut` wait in `pending`
  // (the last TAIL_WINDOW_KEEP_LINES + 1 of them) until text follows them.
  private newlineAt: number[] = [];
  private pending: number[] = [];

  constructor(seed: string) {
    this.text = copyDetached(seed);
    this.note(0, this.text);
  }

  append(delta: string): TextWindow {
    const previousLength = this.text.length + this.pendingTail.length;
    if (delta.length > 0) {
      const detached = copyDetached(delta);
      this.pendingTail = this.pendingTail === '' ? detached : this.pendingTail + detached;
      if (this.pendingTail.length >= LIVE_BUFFER_BLOCK_CHARS) {
        const flatBlock = copyDetached(this.pendingTail);
        this.text = this.text === '' ? flatBlock : this.text + flatBlock;
        this.pendingTail = '';
      }
      this.note(previousLength, delta);
      if (this.text.length + this.pendingTail.length > LIVE_WINDOW_RECUT_CHARS) {
        this.recut(previousLength);
      }
    }
    const full =
      this.text === ''
        ? this.pendingTail
        : this.pendingTail === ''
          ? this.text
          : this.text + this.pendingTail;
    return { text: full, start: this.start };
  }

  // Note `delta`, appended at `from`: where the laid-out text now ends and
  // the newlines it added. Scans only `delta` so `this.text` is not flattened
  // on every reveal frame.
  private note(from: number, delta: string): void {
    const laidOut = delta.trimEnd().length;
    if (laidOut > 0) {
      this.laidOut = from + laidOut;
      if (this.pending.length > 0) {
        this.newlineAt.push(...this.pending);
        this.pending.length = 0;
      }
    }
    for (let j = delta.indexOf('\n'); j >= 0; j = delta.indexOf('\n', j + 1)) {
      const i = from + j;
      (i < this.laidOut ? this.newlineAt : this.pending).push(i);
    }
    const maxRing = TAIL_WINDOW_KEEP_LINES + 1;
    if (this.newlineAt.length > maxRing) {
      this.newlineAt.splice(0, this.newlineAt.length - maxRing);
    }
    if (this.pending.length > maxRing) {
      this.pending.splice(0, this.pending.length - maxRing);
    }
  }

  // Cut just after the last '\n' that keeps LIVE_WINDOW_KEEP_CHARS and
  // TAIL_WINDOW_KEEP_LINES laid-out newlines. The cut stays before the
  // previous end, so a reader of the previous window can still see where
  // it ended (TailClampedText's append check).
  private recut(previousLength: number): void {
    if (this.newlineAt.length <= TAIL_WINDOW_KEEP_LINES) return;
    if (this.pendingTail !== '') {
      const flatTail = copyDetached(this.pendingTail);
      this.text = this.text === '' ? flatTail : this.text + flatTail;
      this.pendingTail = '';
    }
    const keep = Math.max(
      LIVE_WINDOW_KEEP_CHARS,
      this.text.length - previousLength + 1,
      this.text.length - (this.newlineAt[0]! + 1),
    );
    const limit = this.text.length - keep;
    const cut = newlineCutOffset(this.text, this.scannedTo, keep);
    if (cut === null) {
      this.scannedTo = Math.max(this.scannedTo, limit);
      return;
    }
    // Detach the kept suffix so the dropped prefix cannot stay pinned.
    this.text = copyDetached(this.text.slice(cut));
    this.start += cut;
    this.scannedTo = limit - cut;
    this.laidOut -= cut;
    let dropped = 0;
    while (dropped < this.newlineAt.length && this.newlineAt[dropped]! < cut) dropped += 1;
    this.newlineAt.splice(0, dropped);
    for (let i = 0; i < this.newlineAt.length; i += 1) this.newlineAt[i]! -= cut;
    for (let i = 0; i < this.pending.length; i += 1) this.pending[i]! -= cut;
  }
}
