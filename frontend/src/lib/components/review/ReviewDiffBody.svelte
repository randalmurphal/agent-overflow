<script lang="ts">
  import { onDestroy, untrack, type Snippet } from 'svelte';
  import LongListVirtualizer, { type LongListHandle } from '../virtual/LongListVirtualizer.svelte';
  import ReviewFileHeaderRow from './ReviewFileHeaderRow.svelte';
  import ReviewDiffRow from './ReviewDiffRow.svelte';
  import {
    createReviewScrollOwner,
    reviewScrollKey,
    saveReadingPosition,
    savedReadingPosition,
  } from './reviewScroll';
  import type { DiffReviewComment, ReviewThread } from '../../types/models';
  import type { ExpandDirection } from '../../utils/diffContextExpansion';
  import type { PaintedSpans, PatchScopeContext } from '../../stores/diffSpanCache.svelte';
  import type { DiffGap } from '../../utils/patchFiles';
  import type { ReviewFile } from '../../utils/patchParser';
  import {
    captureReadingAnchor,
    resolveReadingAnchor,
    type ReadingAnchor,
  } from '../../utils/reviewAnchor';
  import { REVIEW_JUMP_PULSE_MS } from '../../utils/reviewJumpPulse';
  import { findLineKeyIndex, findLineKeyPath, type ReviewFindPlace } from '../../utils/reviewFindIdentity';
  import { findHitRow, findRowPosition } from '../../utils/reviewFindRows';
  import { reviewDiffKeydown, type ReviewDiffKeysHost } from './reviewDiffKeys';
  import { elementAtEdge } from '../../utils/findReadingEdge';
  import { reportReaderNavigation } from '../../utils/scroll/readerInput';
  import { focusWhenShown } from '../../utils/focusWhenShown';
  import { createLifetime } from '../../utils/lifetime';
  import type { EditorAnchor } from '../../stores/reviewPane.svelte';
  import {
    BlockRowsCache,
    buildReviewRows,
    REVIEW_FILE_GAP_PX,
    REVIEW_FILE_HEADER_BAR_PX,
    REVIEW_COMMIT_CARD_ROW_KEY,
    REVIEW_OVERVIEW_ROW_KEY,
    reviewRowEstimate,
    type CommentAnchor,
    type EditorRow,
    type ReviewLeadRow,
    type ReviewRow,
  } from '../../utils/reviewRows';
  import { standaloneScrollHost, type RowEstimate } from '../../utils/virtual/types';
  import type { LineRange } from '../../utils/reviewRange';
  import type { LineCommentGate } from '../../stores/reviewRangeComments';
  import type { ReviewMediaHost } from '../../stores/reviewDiffMedia.svelte';
  import { isSvgPath } from '../../utils/reviewImageRows';

  // The continuous virtualized review surface: every file's header +
  // line blocks + comment rows in ONE LongListVirtualizer, with a
  // sticky overlay copy of the current file's header (rows are
  // absolutely positioned, so CSS `position: sticky` group containers
  // can't work here — the overlay is driven by findItemIndex instead).
  // A diff taller than a browser can lay out holds a range of its rows
  // at a time; row indices here are always indices of `built.rows`.
  //
  // Estimate coherence: the engine takes its RowEstimate once at
  // construction, so we hand it a stable wrapper that reads the CURRENT
  // build — `data` and `estimate` can never disagree mid-flush. wordWrap
  // and viewMode change per-row exactness / every block height, which
  // the constructor-once engine can't absorb; both remount the
  // virtualizer via {#key geometryKey}.

  // happy-dom reports zero geometry, so unit tests mount every row via
  // the virtualizer's renderAll seam (same gate + reasoning as
  // MessageTimeline: the browser vitest project keeps real windowing).
  const IS_TEST = import.meta.env.MODE === 'test'
    && typeof window !== 'undefined' && 'happyDOM' in window;

  interface Props {
    /** The review subject's identity (conversation, owner epoch and
     * checkout). Keys scroll-position memory. */
    subjectId: string;
    /** The thread row id, or a draft placeholder's synthetic one. Owns the
     * span-cache entries this body requests, which thread switch, delete
     * and draft materialization address by row id. */
    spanOwner: string;
    /** Review scope key segment for scroll-position memory. */
    scope: string;
    files: readonly ReviewFile[];
    viewMode: 'stacked' | 'split';
    wordWrap: boolean;
    collapsedPaths: ReadonlySet<string>;
    onToggleCollapsed: (path: string) => void;
    drafts?: readonly DiffReviewComment[];
    openEditors?: readonly EditorRow[];
    prThreads?: readonly ReviewThread[];
    expandedPRThreadIds?: ReadonlySet<string>;
    /** Renders draft-editor rows. Required whenever `openEditors` is
     * non-empty; absent, those rows render nothing. */
    draftEditor?: Snippet<[editor: EditorRow]>;
    /** Renders comment-thread rows. Required whenever `drafts` is
     * non-empty; absent, those rows render nothing. `pulse` is the
     * row-key jump that landed on the row (utils/reviewJumpPulse), 0
     * for none. */
    commentThread?: Snippet<[threadKey: string, anchor: CommentAnchor, pulse: number]>;
    prThread?: Snippet<[thread: ReviewThread, anchor: CommentAnchor, collapsed: boolean, orphaned: boolean, pulse: number]>;
    /** The lead row (the PR overview, or the picked commit's card) as the
     * list's first row, so it scrolls off with the diff. Absent when
     * neither applies. */
    overview?: Snippet;
    /** Rendered under the lead row when `files` is empty (an empty diff,
     * or every file filtered out), so the lead row still has the list to
     * sit in. */
    empty?: Snippet;
    /** Which lead row `overview` renders; keys its measured height. */
    overviewLead?: ReviewLeadRow;
    /** Fires when the PR overview row leaves or re-enters the viewport
     * top, for the title bar's peek controls. A commit card has no peek
     * controls and never reports. */
    onOverviewOffChange?: (off: boolean) => void;
    /** The diff on screen (ShownDiff.generation), for a pick's check. */
    generation?: number;
    onAddComment?: (anchor: EditorAnchor, generation?: number) => void;
    /** Shift+click on a line's add button (a range comment). */
    onExtendRange?: (anchor: EditorAnchor, generation?: number) => void;
    /** A head-ending commit run: what each line takes. */
    lineComment?: LineCommentGate;
    /** Binary files' images and sizes, and rendered SVGs. Absent (the
     * conflict view), binary files show git's line about them. */
    mediaHost?: ReviewMediaHost;
    /** A line's number gutter menu (Copy link to line). */
    onLineMenu?: (event: MouseEvent, path: string, lineIndex: number) => boolean;
    /** The line ranges a file's rows tint. */
    rangesFor?: (path: string) => readonly LineRange[];
    /** Conflict view only: expands a fold row's hidden lines. */
    onExpandFold?: (path: string, foldId: number) => void;
    /** Diff view only: fetches a hunk gap's hidden context lines. */
    onExpandGap?: (path: string, gap: DiffGap, dir: ExpandDirection) => void;
    /** Diff view only: scope fields for parse-priming span requests
     * (HighlightPatchWithContext). Omitted on the conflict surface. */
    spanContext?: PatchScopeContext | null;
    /** The colors this surface last painted, which lines keep while
     * their file's exact spans are in flight. Owned by the review state. */
    painted?: PaintedSpans | null;
    jumpToFilePath?: string | null;
    onJumpConsumed?: () => void;
    /** Row-key jump (a thread's card, the unresolved stepper): scrolls
     * to the exact row and pulses its card. Keys are buildReviewRows'
     * rowKeys. */
    jumpToRowKey?: string | null;
    onJumpRowConsumed?: () => void;
    onTopFileChange?: (fileIndex: number) => void;
  }

  let {
    subjectId,
    spanOwner,
    scope,
    files,
    viewMode,
    wordWrap,
    collapsedPaths,
    onToggleCollapsed,
    drafts = [],
    openEditors = [],
    prThreads = [],
    expandedPRThreadIds = new Set(),
    draftEditor,
    commentThread,
    prThread,
    overview,
    overviewLead = 'overview',
    empty,
    onOverviewOffChange,
    generation,
    onAddComment,
    onExtendRange,
    lineComment,
    mediaHost,
    onLineMenu,
    rangesFor,
    onExpandFold,
    onExpandGap,
    spanContext = null,
    painted = null,
    jumpToFilePath = null,
    onJumpConsumed,
    jumpToRowKey = null,
    onJumpRowConsumed,
    onTopFileChange,
  }: Props = $props();

  const built = $derived(
    buildReviewRows({
      files, viewMode, collapsedPaths, drafts, openEditors, prThreads, expandedPRThreadIds,
      overview: overview === undefined ? undefined : overviewLead,
      // Without a media host binary files keep git's line.
      renderedPaths: mediaHost?.renderedPaths, newSideOnly: mediaHost?.newSideOnly, media: mediaHost !== undefined,
    }),
  );
  const builtEstimate = $derived(reviewRowEstimate(built, wordWrap));
  // The rows detached editors suggest, by file.
  const targetsByPath = $derived.by(() => {
    const out = new Map<string, CommentAnchor[]>();
    for (const editor of openEditors) {
      if (editor.state !== 'detached' || !editor.suggested) continue;
      out.set(editor.filePath, [...(out.get(editor.filePath) ?? []), editor.suggested]);
    }
    return out;
  });
  // The rows of the blocks this surface renders, for the files it shows.
  const blockRows = new BlockRowsCache();
  $effect.pre(() => {
    blockRows.retain(files);
  });
  onDestroy(() => {
    blockRows.retain([]);
  });
  // Stable identity for the engine's constructor; reads live through
  // the deriveds above (see the coherence note in the header block).
  const estimate: RowEstimate = {
    at: (index) => builtEstimate.at(index),
    isExact: (index) => builtEstimate.isExact?.(index) ?? false,
  };
  const getKey = (_row: ReviewRow, index: number) => built.rowKeys[index];

  const geometryKey = $derived(`${viewMode}:${wordWrap}`);
  const scrollKey = $derived(reviewScrollKey(subjectId, scope, viewMode, wordWrap));

  let scrollEl: HTMLElement | undefined = $state();
  let listRef: LongListHandle | undefined = $state();
  // The scroller for the rebuild effects below, which read it as of their
  // run and never re-run for it (`scrollEl` feeds the list its scrollRef).
  // It is in place before the first of them runs.
  let scroller: HTMLElement | undefined;
  function holdScroller(node: HTMLElement): () => void {
    scroller = node;
    return () => {
      scroller = undefined;
    };
  }
  const scroll = createReviewScrollOwner(() => scrollEl);
  const scrollHost = standaloneScrollHost(scroll.applyScrollTarget, {
    onCompensation: scroll.applyCompensation,
    trackReadingAnchor: trackReviewReadingAnchor,
  });

  // Save under the OUTGOING key ($effect.pre cleanup runs before the
  // flush); also fires at unmount.
  $effect.pre(() => {
    const key = scrollKey;
    return () => saveReadingPosition(key, readingAnchor);
  });

  // Restore once per key, and only once content exists — a scope switch
  // lands its rows a load later, and restoring against the empty state
  // would just clamp to 0. Unrelated rebuilds (collapse toggles) must
  // NOT re-restore, hence the once-per-key gate. A key with nothing saved
  // keeps the line being read (a view mode or wrap change); the reading
  // anchor is still the one captured under the outgoing key, because the
  // rebuild effect below runs after this one.
  let restoredKey = '';
  $effect(() => {
    const key = scrollKey;
    const hasRows = built.rows.length > 0;
    if (!hasRows || restoredKey === key) return;
    restoredKey = key;
    untrack(() => {
      const saved = savedReadingPosition(key);
      const target = saved === undefined ? readingAnchor : saved;
      if (target) restoreAnchor(target);
      else if (saved === null) restoreTop();
      // The engine tail-seeds its window until its first scroll input
      // (chat's bottom-anchored mount seeding). This surface is
      // TOP-anchored, and neither a restore that lands on the current
      // scrollTop (reopen at offset 0) nor a fresh geometry key with no
      // saved position fires a scroll event: the window would sit at the
      // diff's tail while the viewport shows the top (blank until the
      // user scrolls). Feed the engine its real offset explicitly.
      listRef?.revalidate();
    });
  });

  // ------------------------------------------------------------------
  // Sticky overlay header
  // ------------------------------------------------------------------
  let stickyFileIndex = $state(-1);
  let topFileIndex = $state(-1);
  let overviewOff = false;
  // The overlay must stop short of the scroll container's scrollbar —
  // `inset-x-0` on the outer wrapper would paint over it. Classic
  // scrollbars report their width via offsetWidth − clientWidth;
  // overlay scrollbars report 0 and need no inset. Measured via
  // ResizeObserver rather than on every scroll event to avoid forcing
  // synchronous layout mid-scroll.
  let scrollbarInset = $state(0);

  function observeScrollbarInset(el: HTMLElement): (() => void) | undefined {
    const syncInset = (): void => {
      scrollbarInset = el.offsetWidth - el.clientWidth;
    };
    syncInset();
    if (typeof ResizeObserver === 'undefined') return;
    const life = createLifetime();
    life.observe(new ResizeObserver(syncInset), el);
    return life.dispose;
  }

  function setTopFileIndex(fileIndex: number): void {
    if (topFileIndex === fileIndex) return;
    topFileIndex = fileIndex;
    onTopFileChange?.(fileIndex);
  }

  function setOverviewOff(off: boolean): void {
    if (overviewOff === off) return;
    overviewOff = off;
    onOverviewOffChange?.(off);
  }

  function updateSticky(offset: number): void {
    const ref = listRef;
    if (!ref || built.rows.length === 0) {
      stickyFileIndex = -1;
      setTopFileIndex(-1);
      setOverviewOff(false);
      return;
    }
    const rowIndex = ref.findItemIndex(offset);
    const lead = built.rows[0];
    setOverviewOff(lead?.kind === 'overview' && lead.lead === 'overview' && rowIndex > 0);
    const fileIndex = built.fileOfRow[rowIndex] ?? -1;
    setTopFileIndex(fileIndex);
    const headerRow = fileIndex >= 0 ? (built.firstRowOfFile[fileIndex] ?? -1) : -1;
    // Overlay only once the file's own header BAR has started scrolling
    // out under the viewport top — never a duplicate of a fully visible
    // one. The header row's top includes the separation gap, so the bar
    // starts REVIEW_FILE_GAP_PX below the row offset.
    const passedHeader =
      rowIndex > headerRow ||
      (rowIndex === headerRow && offset > ref.getItemOffset(rowIndex) + REVIEW_FILE_GAP_PX);
    stickyFileIndex = fileIndex >= 0 && passedHeader ? fileIndex : -1;
  }

  // ------------------------------------------------------------------
  // Reading anchor: never move the reader unintentionally
  // ------------------------------------------------------------------
  // The top-of-viewport position is tracked as (file, line, pixel
  // delta) on every scroll (math in utils/reviewAnchor.ts). When the
  // row model rebuilds because the CONTENT changed under the same
  // scroll key — a diff reload, a gap expansion, a PR poll replacing
  // thread rows — the anchor is re-located in the new geometry and
  // scrollTop restored to it, so the line being read stays put however
  // much content above it grew or shrank. scrollTop 0 is deliberately
  // unanchored: at the top, the top stays the top. User-driven
  // rebuilds (collapse toggles, opening editors) do NOT re-anchor —
  // files/prThreads identity is unchanged there.
  let readingAnchor: ReadingAnchor | null = null;

  function captureAnchor(offset: number): void {
    const ref = listRef;
    readingAnchor = ref ? captureReadingAnchor(built, files, blockRows, ref, offset) : null;
  }

  // A key saved at the top opens at the top.
  function restoreTop(): void {
    scroll.applyScrollTarget(0);
  }

  // Every scroll made on the reader's behalf (a file, row, comment or
  // sticky-header jump) goes through here and is reported as theirs, so a
  // pending find reveal ends. Find's own reveal (revealFindPlace,
  // scrollFindBy) and keeping the reader's place (restoreAnchor,
  // restoreTop, the virtualizer's writes) do not.
  function navigateToIndex(index: number, opts?: { offset?: number }): void {
    reportReaderNavigation(scrollEl);
    listRef?.scrollToIndex(index, opts);
  }

  function restoreAnchor(target: ReadingAnchor): void {
    const ref = listRef;
    if (!ref) return;
    const position = resolveReadingAnchor(built, files, blockRows, target);
    if (!position) return;
    if (ref.holds(position.index)) {
      scroll.applyScrollTarget(Math.max(0, ref.getItemOffset(position.index) + position.offset));
    } else {
      ref.scrollToIndex(position.index, { offset: position.offset });
    }
  }

  // Geometry can change without a scroll event (collapse toggle above
  // the viewport, reload): re-read against the current offset. Content
  // identity changes additionally restore the reading anchor first.
  // Initial-value captures are deliberate: these are change trackers,
  // re-assigned on every effect run.
  // svelte-ignore state_referenced_locally
  let prevFiles = files;
  // svelte-ignore state_referenced_locally
  let prevPrThreads: readonly ReviewThread[] = prThreads;
  // svelte-ignore state_referenced_locally
  let prevScrollKey = scrollKey;
  // The focused comment editor, with its offset from the viewport top, the
  // control in it that has focus and the caret, read before a rebuild
  // reaches the list: a reload keeps that editor where it was on screen
  // rather than the line above, even when its row moved out of the rows the
  // list holds (which unmounts it).
  interface FocusedEditor {
    id: string;
    top: number;
    /** The focused control's key in the editor (data-editor-control). */
    control: string | null;
    selection: [number, number, 'forward' | 'backward' | 'none'] | null;
  }
  let focusedEditor: FocusedEditor | null = null;
  let refocus: (() => void) | null = null;
  function editorNode(id: string): Element | null {
    return scrollEl?.querySelector(`[data-review-editor-id="${CSS.escape(id)}"]`) ?? null;
  }
  function editorTop(id: string): number | null {
    const el = scrollEl;
    const node = editorNode(id);
    return el && node ? node.getBoundingClientRect().top - el.getBoundingClientRect().top : null;
  }
  $effect.pre(() => {
    void built;
    untrack(() => {
      focusedEditor = null;
      const el = scroller;
      const active = typeof document === 'undefined' ? null : document.activeElement;
      const node = active instanceof Element && el?.contains(active) ? active.closest('[data-review-editor-id]') : null;
      const id = node?.getAttribute('data-review-editor-id');
      const top = id ? editorTop(id) : null;
      if (!id || top === null) return;
      const selection = active instanceof HTMLTextAreaElement
        ? [active.selectionStart, active.selectionEnd, active.selectionDirection] as FocusedEditor['selection']
        : null;
      focusedEditor = { id, top, control: active!.getAttribute('data-editor-control'), selection };
    });
  });
  // Puts the focused editor's row back at the offset the box had, by its
  // index in the list (the row may not be mounted), then focuses the same
  // control of the box once it shows (the text with its caret): the element
  // that kept focus, or the one a remount put in its place. Then the offset
  // is corrected by where the box is measured. False when the editor has no
  // row now.
  function restoreFocusedEditor(keep: FocusedEditor): boolean {
    const el = scrollEl;
    const ref = listRef;
    const index = built.rowKeys.indexOf(`d:${keep.id}`);
    if (!el || !ref || index < 0) return false;
    const top = editorTop(keep.id);
    if (top === null) ref.scrollToIndex(index, { offset: -keep.top });
    else if (top !== keep.top) scroll.applyScrollTarget(Math.max(0, el.scrollTop + top - keep.top));
    const control = (): HTMLElement | null => {
      const node = editorNode(keep.id);
      const same = keep.control ? node?.querySelector<HTMLElement>(`[data-editor-control="${CSS.escape(keep.control)}"]:not(:disabled)`) : null;
      return same ?? node?.querySelector('textarea') ?? null;
    };
    refocus?.();
    refocus = focusWhenShown(control, (area) => {
      if (keep.selection && area instanceof HTMLTextAreaElement) area.setSelectionRange(...keep.selection);
      const now = editorTop(keep.id);
      if (now !== null && now !== keep.top) scroll.applyScrollTarget(Math.max(0, el.scrollTop + now - keep.top));
    });
    return true;
  }
  $effect(() => () => refocus?.());
  $effect(() => {
    void built;
    untrack(() => {
      const contentChanged = files !== prevFiles || prThreads !== prevPrThreads;
      const keyChanged = scrollKey !== prevScrollKey;
      prevFiles = files;
      prevPrThreads = prThreads;
      prevScrollKey = scrollKey;
      const keep = focusedEditor;
      focusedEditor = null;
      if (contentChanged && !keyChanged && keep && restoreFocusedEditor(keep)) {
        // The focused editor holds its place.
      } else if (contentChanged && !keyChanged && readingAnchor) restoreAnchor(readingAnchor);
      const offset = scroller?.scrollTop ?? 0;
      updateSticky(offset);
      captureAnchor(offset);
    });
  });

  $effect(() => {
    const path = jumpToFilePath;
    const ref = listRef;
    if (!path || !ref || built.rows.length === 0) return;
    const fileIndex = files.findIndex((file) => file.path === path);
    const headerRow = fileIndex >= 0 ? (built.firstRowOfFile[fileIndex] ?? -1) : -1;
    if (headerRow < 0) return;
    untrack(() => {
      navigateToIndex(headerRow);
      onJumpConsumed?.();
    });
  });

  // Row-key jump. The store expands the file (and thread) BEFORE setting
  // the key, so the same flush's row model already contains the target
  // row; the key is consumed either way so a stale request can't re-fire
  // on a later rebuild. The landed-on row's card pulses: the row is held
  // here, with a generation so the same row pulses again on a repeat
  // jump, for the pulse's lifetime and then forgotten, so a later
  // remount of the row (it is virtualized) does not replay the pulse.
  let pulse: { rowKey: string; generation: number } | null = $state(null);
  const pulseLife = createLifetime();
  onDestroy(pulseLife.dispose);
  let endPulse: (() => void) | null = null;
  const pulseRow = $derived.by(() => {
    const current = pulse;
    return current ? (built.rows[built.rowKeys.indexOf(current.rowKey)] ?? null) : null;
  });
  $effect(() => {
    const key = jumpToRowKey;
    const ref = listRef;
    if (!key || !ref || built.rows.length === 0) return;
    const rowIndex = built.rowKeys.indexOf(key);
    untrack(() => {
      onJumpRowConsumed?.();
      if (rowIndex < 0) return;
      // The lead row (the overview, a commit's or run's card) is a
      // destination, not a find: no pulse, and it sits above every file
      // so nothing overlays its top.
      if (key === REVIEW_OVERVIEW_ROW_KEY || key === REVIEW_COMMIT_CARD_ROW_KEY) {
        navigateToIndex(rowIndex);
        return;
      }
      navigateToIndex(rowIndex, { offset: -REVIEW_FILE_HEADER_BAR_PX });
      pulse = { rowKey: key, generation: (pulse?.generation ?? 0) + 1 };
      endPulse?.();
      endPulse = pulseLife.timeout(() => { pulse = null; }, REVIEW_JUMP_PULSE_MS);
    });
  });

  const stickyFile = $derived(stickyFileIndex >= 0 ? (files[stickyFileIndex] ?? null) : null);

  // The overlay's chevron. A script function rather than an inline closure
  // so the sticky file is read once, under a guard: the header's other
  // expressions carry the `collapsedPaths` prop as a second dep, and a
  // template deref of `stickyFile` beside it can be asked to render after
  // the sticky file cleared and before the branch tears down.
  function toggleStickyFile(): void {
    const file = stickyFile;
    if (file) onToggleCollapsed(file.path);
  }

  // The sticky bar's SVG toggle, as the header row's (ReviewDiffRow).
  const stickyRendered = $derived.by(() => {
    const file = stickyFile;
    return mediaHost && file && isSvgPath(file.path) && !file.header?.binary ? mediaHost.renderedPaths.has(file.path) : undefined;
  });
  function toggleStickyRendered(): void {
    const file = stickyFile;
    if (file) mediaHost?.toggleRendered(file.path);
  }

  function jumpToStickyFile(): void {
    const headerRow = built.firstRowOfFile[stickyFileIndex] ?? -1;
    if (headerRow >= 0) navigateToIndex(headerRow);
  }

  const keysHost: ReviewDiffKeysHost = {
    built: () => built,
    files: () => files,
    list: () => listRef,
    navigateToIndex,
    scrollTop: () => scrollEl?.scrollTop ?? 0,
    onAddComment: () => onAddComment,
  };
  const handleKeydown = reviewDiffKeydown(keysHost);

  /** Find: the (file, line) at the reading edge (the viewport top, below
   * the sticky file bar), in find-hit order. Inside a block of lines, the
   * line laid out across the edge (lines wrap); its block's first line
   * when none is (a gap or fold row). */
  export function findReadingPosition(): { fileIndex: number; line: number } | null {
    const el = scrollEl;
    const list = listRef;
    if (!el || !list || built.rows.length === 0) return null;
    const inset = stickyFile ? REVIEW_FILE_HEADER_BAR_PX : 0;
    const at = list.findItemIndex(el.scrollTop + inset);
    const position = findRowPosition(built, at);
    if (!position || built.rows[at]?.kind !== 'line-block') return position;
    const path = files[position.fileIndex]?.path;
    const lines = [...el.querySelectorAll<HTMLElement>('[data-find-key^="l:"]')].filter((line) => findLineKeyPath(line.dataset.findKey!) === path);
    const line = findLineKeyIndex(elementAtEdge(lines, el.getBoundingClientRect().top + inset)?.dataset.findKey ?? '');
    return line !== null && line >= position.line ? { fileIndex: position.fileIndex, line } : position;
  }

  /** Find: scrolls the row showing a match at `at` (resolved against the
   * files shown, reviewFindRows.ts) so its line sits a third down the
   * viewport. False when the row model does not show it. */
  export function revealFindPlace(at: { fileIndex: number; place: ReviewFindPlace }): boolean {
    const ref = listRef;
    const target = ref ? findHitRow(built, files, at) : null;
    if (!ref || !target) return false;
    ref.scrollToIndex(target.index, { offset: target.within - Math.round(ref.getViewportSize() / 3) });
    return true;
  }

  /** Find: moves the view by `delta` pixels through the scroll owner. */
  export function scrollFindBy(delta: number): void {
    const el = scrollEl;
    if (el && delta !== 0) scroll.applyScrollTarget(Math.max(0, el.scrollTop + delta));
  }

  // Intra-row straddle-shift tracking (`sampleReadingAnchor`) only matters when
  // the top straddling row can grow or shrink internally (overview, comments,
  // editors, or wrapped line blocks whose lines re-wrap on width/text hydration).
  // Unwrapped line blocks and static headers/media never change height internally.
  function trackReviewReadingAnchor(offset?: number): boolean {
    const ref = listRef;
    if (!ref || built.rows.length === 0) return false;
    const at = offset ?? ref.getScrollOffset();
    const row = built.rows[ref.findItemIndex(at)];
    if (!row) return false;
    if (row.kind === 'line-block') return wordWrap;
    return (
      row.kind !== 'file-header' &&
      row.kind !== 'surface-end' &&
      row.kind !== 'media'
    );
  }

</script>

<div class="relative h-full min-h-0 min-w-0 flex-1" data-testid="review-diff-body">
  {#if stickyFile}
    <!-- left/right match the row slabs' inset (--review-slab-inset). -->
    <div
      class="absolute left-[var(--review-slab-inset)] top-0 z-10 shadow-sheet"
      style:right="calc({scrollbarInset}px + var(--review-slab-inset))"
      data-testid="review-sticky-header"
    >
      <ReviewFileHeaderRow
        file={stickyFile}
        collapsed={collapsedPaths.has(stickyFile?.path ?? '')}
        onToggle={toggleStickyFile}
        rendered={stickyRendered}
        onToggleRendered={toggleStickyRendered}
        overlay
        onJump={jumpToStickyFile}
      />
    </div>
  {/if}
  <div
    bind:this={scrollEl}
    {@attach holdScroller}
    {@attach observeScrollbarInset}
    class="h-full overflow-y-auto bg-surface-0 focus:outline-none"
    style:overflow-anchor="none"
    tabindex="0"
    role="grid"
    aria-label="Review diff"
    data-pane-scroller
    data-testid="review-scroll"
    onkeydown={handleKeydown}
  >
    {#key geometryKey}
      <LongListVirtualizer
        bind:this={listRef}
        data={built.rows}
        {getKey}
        scrollRef={scrollEl}
        {estimate}
        renderAll={IS_TEST}
        {scrollHost}
        onscroll={(offset) => { updateSticky(offset); captureAnchor(offset); }}
        onscrollend={() => saveReadingPosition(scrollKey, readingAnchor)}
      >
        {#snippet children(row: ReviewRow)}
          <ReviewDiffRow
            {row}
            file={files[row.fileIndex]}
            targets={row.kind === 'line-block' ? targetsByPath.get(files[row.fileIndex]?.path ?? '') : undefined}
            {blockRows}
            collapsed={collapsedPaths.has(files[row.fileIndex]?.path ?? '')}
            {onToggleCollapsed}
            {spanOwner}
            {spanContext}
            {painted}
            {wordWrap}
            pulse={row === pulseRow && pulse ? pulse.generation : 0}
            {overview}
            {draftEditor}
            {commentThread}
            {prThread}
            {generation}
            {onAddComment}
            {onExtendRange}
            {lineComment}
            {mediaHost}
            split={viewMode === 'split'}
            {onLineMenu}
            {rangesFor}
            {onExpandFold}
            {onExpandGap}
          />
        {/snippet}
      </LongListVirtualizer>
    {/key}
    {#if files.length === 0}
      {@render empty?.()}
    {/if}
  </div>
</div>
