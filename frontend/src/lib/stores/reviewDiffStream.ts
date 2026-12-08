import { errString } from '../utils/errors';
import { ReadReviewDiff, ReleaseReviewDiff, type ReviewDiffChunk, type ReviewDiffOpened } from './bindings';
import { withBackendTarget } from '../transport/backends';
import type { BackendKey } from '../transport/backendKey';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { ignoreRejection } from '../utils/ignoreFailure';
import { PatchParser } from '../utils/patchParser';
import type { PatchTextLost, PatchTextSource } from '../utils/patchChunks';

// A review diff read from the backend in chunks. An Open*Diff call returns
// the first chunk and, when the patch continues, a handle that only the
// connection that opened it can read; every call on it is pinned to that
// computer. The handle is released when the read is abandoned, and at the
// end of the patch when all of its text fit the memory budget; otherwise
// the read's store keeps it to read evicted text again until the read is
// disposed.
//
// The store holds each chunk's text as its UTF-8 bytes (utils/patchChunks.ts);
// nothing here keeps a chunk's text once the store has it.

/** Bytes asked of each ReadReviewDiff (the backend clamps to its bounds). */
export const REVIEW_DIFF_READ_BYTES = 2 * 1024 * 1024;

export interface ReviewDiffRead {
  /** The whole patch, ended. */
  parser: PatchParser;
  /** Runs once when evicted text of the patch can no longer be read. */
  onLost(listener: (err: PatchTextLost) => void): void;
  /** Releases the handle, if the read kept it, and the text's budget. */
  dispose(): void;
  /** The files handle the open this patch came from answered ('' for
   * an edits diff). */
  files: string;
}

export interface ReviewDiffReadOptions {
  /** Checked between chunks; a true answer stops the read. */
  cancelled: () => boolean;
  /** Runs after each chunk but the last, with the parser being filled. A
   * retry fills a new parser; the parser a failed or cancelled read
   * filled is disposed. */
  onProgress?: (parser: PatchParser) => void;
  /** Runs when an Open answers, before the rest is read. A retry opens
   * again. */
  onOpened?: (opened: ReviewDiffOpened) => void;
}

/** One diff the review surface can read: which computer serves it and the
 * Open*Diff call that opens it. */
export class ReviewDiffSource {
  private first: Promise<ReviewDiffOpened> | null = null;

  constructor(
    readonly backend: BackendKey,
    private readonly openDiff: () => Promise<ReviewDiffOpened>,
    /** The open's inputs are immutable revisions (a PR revision, or
     * commits by sha), so opening it again answers the same diff and its
     * file handle names the same bytes. False for an open that reads the
     * working tree or resolves a branch name. */
    readonly revisionPinned = false,
  ) {}

  /** Sends the Open call now, so it overlaps the caller's other requests. */
  start(): this {
    this.first ??= this.open();
    return this;
  }

  /** Gives up a source that will not be read, releasing the handle a
   * started Open returns. */
  abandon(): void {
    const first = this.first;
    this.first = null;
    void ignoreRejection(first?.then((opened) => this.release(opened.id)), 'best-effort');
  }

  /**
   * Reads the whole patch. Returns null when `cancelled` stops it. A read
   * whose handle was lost (the connection that opened it ended) or whose
   * diff stopped verifying is retried once from a fresh Open.
   */
  async read(options: ReviewDiffReadOptions): Promise<ReviewDiffRead | null> {
    try {
      return await this.readOnce(options);
    } catch (err) {
      if (!retryableReadError(err) || options.cancelled()) throw err;
      return this.readOnce(options);
    }
  }

  private async readOnce({ cancelled, onProgress, onOpened }: ReviewDiffReadOptions): Promise<ReviewDiffRead | null> {
    const pending = this.first ?? this.open();
    this.first = null;
    const opened = await pending;
    const id = opened.id;
    const files = opened.filesHandle ?? '';
    const parser = new PatchParser();
    const store = parser.store;
    // The store owns the handle from here: it releases it on dispose.
    if (id) store.attachSource(this.textSource(id));
    let read: ReviewDiffRead | null = null;
    try {
      onOpened?.(opened);
      let chunk = opened.chunk;
      for (;;) {
        if (cancelled()) return null;
        parser.append(chunk.data, chunk);
        // The store holds the text's bytes. The answer, which the open's
        // promise or the next read's wait still holds, lets the text go.
        chunk.data = '';
        if (chunk.eof) break;
        if (!id) throw new Error('review diff: the backend returned no handle for an unfinished diff');
        onProgress?.(parser);
        chunk = await this.readChunk(id, chunk.nextOffset, REVIEW_DIFF_READ_BYTES);
      }
      // Releases the handle when all of the text stayed resident.
      parser.end();
      read = {
        parser,
        onLost: (listener) => store.whenLost(listener),
        dispose: () => store.dispose(),
        files,
      };
      return read;
    } finally {
      if (!read) store.dispose();
    }
  }

  /** Opens the diff again for a new file handle, reading none of its
   * patch (the server forgot the last one). */
  async reopenFiles(): Promise<string> {
    if (!this.revisionPinned) throw new Error('This diff reads the working tree; reload it to read its files again.');
    const opened = await this.open();
    this.release(opened.id);
    return opened.filesHandle ?? '';
  }

  // Reads an evicted chunk again: the same offset and a window no larger
  // than the first read's cut the same chunk (gitdiff.ChunkCut).
  private textSource(id: string): PatchTextSource {
    return {
      read: async (offset, nextOffset) => {
        const chunk = await this.readChunk(id, offset, nextOffset - offset);
        return { data: chunk.data, nextOffset: chunk.nextOffset };
      },
      release: () => this.release(id),
    };
  }

  private readChunk(id: string, offset: number, maxBytes: number): Promise<ReviewDiffChunk> {
    return withBackendTarget(this.backend, () => ReadReviewDiff(id, offset, maxBytes));
  }

  private open(): Promise<ReviewDiffOpened> {
    return withBackendTarget(this.backend, this.openDiff);
  }

  private release(id: string): void {
    if (!id) return;
    withBackendTarget(this.backend, () => ReleaseReviewDiff(id)).catch((err: unknown) => {
      // The backend closes the diff with its connection, so a failed
      // release holds it at most until then.
      reportFrontendDiagnostic('review diff: release failed', errString(err));
    });
  }
}

function retryableReadError(err: unknown): boolean {
  const message = errString(err);
  return message.includes('review diff: not open')
    || message.includes('the diff changed since it was opened');
}
