<script lang="ts">
  import { isLocalEnter } from '../../utils/localEnter';
  // Shared pane title: the renameable, draggable title that sits at the
  // start of a pane header. Extracted from ChatHeader so the terminal pane
  // header (and any future pane surface) gets the exact same behavior —
  // left-click is the drag handle (reorder the pane), right-click renames
  // inline (Enter and blur submit via RenameThread, Escape cancels). Pane focus
  // is marked on the header's separator by PaneHeaderLine, not here.
  //
  // Wrapper-less on purpose: it emits the input-or-button directly into the
  // parent header's flex so callers keep their own layout. Each consumer
  // renders its own leading element (chat → attention dot, terminal → glyph)
  // as a sibling before this component.

  import { tick } from 'svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import {
    registerPaneTitleRename,
    renameThreadTitle,
  } from '../../stores/paneTitleRename';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { togglePanePromotion } from '../../stores/panes.svelte';
  import { getPromotedPaneId } from '../../stores/paneLayout.svelte';
  import { assistantDisplayName } from '../../stores/assistants.svelte';
  import { createLifetime } from '../../utils/lifetime';

  interface Props {
    pane: ThreadPane;
    onPaneDragStart?: (event: DragEvent) => void;
    /**
     * Compact chat header: the title keeps one line and takes the row's
     * spare width. Instead of an ellipsis, the text fades at the edge it
     * runs past and the line swipes sideways to read the rest.
     */
    fade?: boolean;
    /**
     * The host header's flex rules for the truncating title (how it gives
     * way to its siblings). Unused with `fade`, which takes the spare width.
     */
    class?: string;
    titleTestId?: string;
    inputTestId?: string;
  }

  let {
    pane,
    onPaneDragStart,
    fade = false,
    class: className = '',
    titleTestId = 'pane-title',
    inputTestId = 'pane-title-input',
  }: Props = $props();

  // Inline-rename state: a local string buffer + editing toggle so the input
  // is controlled without disturbing the pane/thread state until commit.
  //
  // Each is keyed on the thread id, so a thread switch bails out of any
  // in-flight rename; otherwise a switch-thread-mid-edit would silently rename
  // the wrong thread on Enter. The id goes through a $derived cutoff: events.ts
  // reassigns pane.thread on every SAME-id activity/status patch
  // (replaceThread({ ...pane.thread, … })), and state keyed on the object would
  // close an open rename mid-edit on each one, dropping the user's draft. The
  // derived does not propagate while the id is value-equal.
  const renameThreadId = $derived(pane.thread?.id);
  let editing = $derived.by(() => (void renameThreadId, false));
  let draftTitle = $derived.by(() => (void renameThreadId, ''));
  let inputEl: HTMLInputElement | undefined = $state(undefined);
  let renamePending = $derived.by(() => (void renameThreadId, false));
  // A refused rename (an assistant's name in use) stays open with the
  // refusal beside it, naming the assistant that holds the name.
  let renameError = $derived.by((): string | null => (void renameThreadId, null));

  // Published so the composer's bare `/rename` opens THIS editor rather than
  // growing a second rename surface. Registered per pane, like the composer
  // pickers, so a multi-pane layout routes the command to the right one.
  $effect(() => registerPaneTitleRename(pane.paneId, { start: startRename }));

  function startRename(): void {
    if (!pane.thread || !pane.threadId) return;
    draftTitle = pane.thread.title;
    editing = true;
    void tick().then(() => {
      // preventScroll: DOM focus must never scroll the pane strip (see
      // paneComposerFocus.ts) — reveal belongs to revealPane alone.
      inputEl?.focus({ preventScroll: true });
      inputEl?.select();
    });
  }

  function cancelRename(): void {
    editing = false;
    draftTitle = '';
    renameError = null;
  }

  async function commitRename(): Promise<void> {
    if (!pane.thread || !pane.threadId) return;
    // Empty and no-op submits both bail quietly inside renameThreadTitle —
    // the user already sees the current title, so there's nothing to report.
    const threadId = pane.threadId;
    const currentTitle = pane.thread.title;
    renamePending = true;
    let refused = false;
    try {
      const result = await renameThreadTitle(threadId, draftTitle, currentTitle);
      if (!result.ok && result.error) {
        if (result.nameTaken) {
          refused = true;
          renameError = result.error;
        } else {
          pane.setGeneralError(result.error, result.cause);
        }
      }
    } finally {
      renamePending = false;
      if (refused) {
        void tick().then(() => inputEl?.focus({ preventScroll: true }));
      } else {
        editing = false;
        draftTitle = '';
        renameError = null;
      }
    }
  }

  // The fade is two custom properties on the scroller, set from its
  // scroll position: a fade appears only on an edge with text beyond it,
  // so a title that fits shows none and a swiped-to-the-end title fades
  // on the left alone. Measured on scroll, on resize and on a title change.
  // The fade spans about two characters at the title's own size, so the
  // last visible letters dim rather than reading as cut.
  const FADE = '2em';
  let scrollerEl: HTMLElement | undefined = $state(undefined);
  const titleText = $derived(pane.thread ? assistantDisplayName(pane.thread) : '');
  let titleFadeActive = $state(false);
  let lastFadeLeft = '';
  let lastFadeRight = '';
  let fadeFrame = 0;

  function updateFade(): void {
    const el = scrollerEl;
    if (!el) return;
    const beyondRight = el.scrollWidth - el.clientWidth - el.scrollLeft;
    const nextLeft = el.scrollLeft > 1 ? FADE : '0px';
    const nextRight = beyondRight > 1 ? FADE : '0px';
    const active = nextLeft !== '0px' || nextRight !== '0px';
    if (active !== titleFadeActive) {
      titleFadeActive = active;
    }
    if (nextLeft !== lastFadeLeft) {
      lastFadeLeft = nextLeft;
      el.style.setProperty('--fade-left', nextLeft);
    }
    if (nextRight !== lastFadeRight) {
      lastFadeRight = nextRight;
      el.style.setProperty('--fade-right', nextRight);
    }
  }

  function scheduleUpdateFade(): void {
    if (typeof requestAnimationFrame === 'undefined') {
      updateFade();
      return;
    }
    if (fadeFrame) return;
    fadeFrame = requestAnimationFrame(() => {
      fadeFrame = 0;
      updateFade();
    });
  }

  function observeFade(node: HTMLElement): (() => void) | undefined {
    lastFadeLeft = '';
    lastFadeRight = '';
    if (typeof ResizeObserver === 'undefined') return;
    const life = createLifetime();
    life.observe(new ResizeObserver(() => scheduleUpdateFade()), node);
    life.add(() => {
      if (fadeFrame) {
        cancelAnimationFrame(fadeFrame);
        fadeFrame = 0;
      }
    });
    return life.dispose;
  }

  $effect(() => {
    void titleText;
    updateFade();
  });

  function handleKeydown(e: KeyboardEvent): void {
    // Enter confirms the IME candidate while composing a CJK title; committing
    // the rename here would save the pre-composition text and exit edit mode.
    if (isLocalEnter(e) && isImeComposingEvent(e)) return;
    if (isLocalEnter(e)) {
      e.preventDefault();
      void commitRename();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      cancelRename();
    }
  }
</script>

{#if pane.thread}
  {#if editing}
    <!-- The editor takes the header's spare width from an 8rem floor, so a
         wrapping host (ChatHeader) places it as it places a long title. A
         refusal shares the editor's place, up to half of it: on its own it
         would be one more item for the host to find a row for. -->
    <span class="flex min-w-0 grow basis-[8rem] items-center gap-2">
    <input
      bind:this={inputEl}
      type="text"
      bind:value={draftTitle}
      onkeydown={handleKeydown}
      onblur={() => void commitRename()}
      disabled={renamePending}
      data-testid={inputTestId}
      aria-label="Rename Thread"
      aria-invalid={renameError !== null}
      oninput={() => { renameError = null; }}
      class="text-sm compact:text-base font-medium text-fg bg-surface-2/60 rounded-[var(--radius-field)] px-1.5 py-0.5 min-w-0 flex-1 outline-none focus-visible:ring-2 focus-visible:ring-accent/40 disabled:opacity-60"
    />
    {#if renameError}
      <span role="alert" class="min-w-0 max-w-[50%] shrink truncate text-[0.6875rem] text-error" title={renameError} data-testid="pane-title-rename-error">{renameError}</span>
    {/if}
    </span>
  {:else}
    <!-- Title is the pane drag-handle. Right-click renames; mousedown + drag
         reorders the pane. Left-click is reserved for the drag gesture so a
         fast click doesn't accidentally start an edit. Double-click
         maximizes the pane or restores it, as a window title bar does. -->
    <button
      type="button"
      oncontextmenu={(event) => {
        event.preventDefault();
        startRename();
      }}
      draggable={onPaneDragStart != null && !isCompactLayout()}
      ondragstart={(event) => onPaneDragStart?.(event)}
      ondblclick={() => {
        if (!isCompactLayout()) togglePanePromotion(pane.paneId);
      }}
      data-testid={titleTestId}
      title={isCompactLayout()
        ? `${titleText} (right-click to rename)`
        : `${titleText} (double-click to ${getPromotedPaneId() === pane.paneId ? 'restore' : 'maximize'}, right-click to rename)`}
      class={[
        'text-sm font-medium min-w-0 text-left bg-transparent border-none px-1.5 py-0.5 compact:py-1.5 compact:select-none rounded-[var(--radius-field)] text-fg transition-colors hover:bg-surface-2/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40',
        fade ? 'flex-1 overflow-hidden' : `truncate ${className}`,
        onPaneDragStart ? 'cursor-grab active:cursor-grabbing' : 'cursor-default',
      ].join(' ')}
    >
      {#if fade}
        <span
          bind:this={scrollerEl}
          {@attach observeFade}
          onscroll={updateFade}
          class="pane-title-fade block overflow-clip whitespace-nowrap"
          data-title-fade={titleFadeActive ? '' : undefined}
          data-testid="{titleTestId}-scroller"
        >{titleText}</span>
      {:else}
        {titleText}
      {/if}
    </button>
  {/if}
{/if}

<style>
  /* A swipeable line, not a scrollbar: hide the bar, keep the swipe from
     pulling the screen sideways, and mask the edge that has more text
     behind it. Gated on [data-title-fade] (stamped by updateFade only while
     the title overflows) so a fitting title stays `overflow: clip` with no
     scroller, overscroll containment, or mask backing store. */
  .pane-title-fade[data-title-fade] {
    overflow-x: auto;
    overflow-y: hidden;
    scrollbar-width: none;
    overscroll-behavior-x: contain;
    -webkit-mask-image: linear-gradient(
      to right,
      transparent,
      black var(--fade-left, 0px),
      black calc(100% - var(--fade-right, 0px)),
      transparent
    );
    mask-image: linear-gradient(
      to right,
      transparent,
      black var(--fade-left, 0px),
      black calc(100% - var(--fade-right, 0px)),
      transparent
    );
  }
  .pane-title-fade::-webkit-scrollbar {
    display: none;
  }
</style>
