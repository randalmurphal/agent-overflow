// Append-only growth resumes at the previous trailing line. The detector
// keeps the context just before it, so the first new line can still settle
// its predecessor. Split only the delta into lines and join the partial
// line at the seam. Re-splitting and scanning the whole document on each
// reveal tick would cost quadratic work over a message.
//
// A correction must start a fresh scan even when the previously committed
// bytes match. A boundary can depend on the line after it.

import { BoundaryDetector } from './BoundaryDetector';
import { createInitialContext } from './detector';
import type { BoundarySplit } from './split';
import {
  createProvenAppend,
  resolveMarkdownAppend,
  markdownText,
  type MarkdownSource,
} from '../parser/provenAppend';

export class StreamingBoundarySplitter {
  private detector = new BoundaryDetector();
  // The last settled line and its start let us advance the committed
  // offset using just the newly settled lines. The source can end before
  // that line gets its terminating newline.
  private committedLine = -1;
  private committedOffset = 0;
  private committedLineStart = 0;
  // Only the live lines and detector's two-line lookback retain text.
  private cachedText = '';
  private cachedLines: string[] = [];
  // Exact split strings from the previous call. On append, only the bounded
  // volatile tail is sliced when a boundary advances. Slicing `text` itself
  // would flatten the full growing V8 cons string on every reveal.
  private cachedPrefix = '';
  private cachedTail = '';

  // Return each proof with its text. Only a growing side can carry a
  // proof, and a boundary advance replaces the tail even on an append.
  split(source: MarkdownSource): BoundarySplit<MarkdownSource> {
    const text = markdownText(source);
    if (text === this.cachedText) return { prefix: this.cachedPrefix, tail: this.cachedTail };
    if (text.length === 0) {
      this.reset();
      return { prefix: '', tail: '' };
    }
    const append = resolveMarkdownAppend(source, this.cachedText);
    const rewritten = !append && this.cachedText !== '';
    if (rewritten) this.reset();

    const scanStartLine = Math.max(this.committedLine + 1, this.cachedLines.length - 1);
    let tail: MarkdownSource;
    if (!append || this.cachedLines.length === 0) {
      this.cachedLines = text.split('\n');
      tail = text;
    } else {
      const { delta } = append;
      const lines = this.cachedLines;
      const extra = delta.split('\n');
      lines[lines.length - 1] += extra[0];
      for (let i = 1; i < extra.length; i++) lines.push(extra[i]);
      tail = createProvenAppend(this.cachedTail, delta);
    }
    this.cachedTail = markdownText(tail);
    this.cachedText = text;
    const lines = this.cachedLines;
    const previousCommittedOffset = this.committedOffset;
    const result = this.detector.findStableBoundary(lines, scanStartLine, createInitialContext());
    if (result.line > this.committedLine) {
      // Walk only the newly committed region: start from the stable
      // start-of-line base rather than re-walking from line 0 like
      // `offsetAfterLine` (O(n) per commit adds up to O(n²) over a
      // message that commits often). The trailing +1 assumes a
      // terminating newline; capping at text.length reproduces
      // offsetAfterLine's last-line (no trailing newline) case.
      const prevCommitted = Math.max(this.committedLine, 0);
      let start = this.committedLineStart;
      for (let i = prevCommitted; i < result.line; i++) {
        start += lines[i].length + 1;
      }
      // Release committed line substrings strictly behind the detector's
      // 2-line lookback (`lines[lineIndex - 2]` in BoundaryDetector).
      const clearEnd = result.line - 1;
      for (let i = Math.max(0, prevCommitted - 1); i < clearEnd; i++) {
        lines[i] = '';
      }
      this.committedLine = result.line;
      this.committedLineStart = start;
      this.committedOffset = Math.min(start + lines[result.line].length + 1, text.length);
      // Drop cached contexts for lines now permanently inside the prefix;
      // keep committedLine itself for the next resume's context read.
      this.detector.clearContextCache(this.committedLine);
    }
    // Retain only the possible resume points for the next append,
    // including while a long fence is still open.
    this.detector.retainContextCheckpoints(
      this.committedLine,
      lines.length - 2,
    );

    if (rewritten) {
      this.cachedPrefix = text.slice(0, this.committedOffset);
      this.cachedTail = text.slice(this.committedOffset);
      return { prefix: this.cachedPrefix, tail: this.cachedTail };
    }
    const advance = this.committedOffset - previousCommittedOffset;
    if (!advance) return { prefix: this.cachedPrefix, tail };
    if (advance > this.cachedTail.length) {
      throw new Error('streaming boundary cache advanced past its tail');
    }
    const prefix = createProvenAppend(this.cachedPrefix, this.cachedTail.slice(0, advance));
    this.cachedPrefix = prefix.next;
    this.cachedTail = this.cachedTail.slice(advance);
    return { prefix, tail: this.cachedTail };
  }

  private reset(): void {
    this.detector = new BoundaryDetector();
    this.committedLine = -1;
    this.committedOffset = 0;
    this.committedLineStart = 0;
    this.cachedText = '';
    this.cachedLines = [];
    this.cachedPrefix = '';
    this.cachedTail = '';
  }
}
