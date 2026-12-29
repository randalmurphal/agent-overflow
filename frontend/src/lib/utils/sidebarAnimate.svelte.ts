import { onMount, untrack } from 'svelte';
import { sineInOut } from 'svelte/easing';
import type { TransitionConfig } from 'svelte/transition';
import { motionReduced } from './reducedMotion';
import { animateAndRelease, type ManagedAnimation } from './releaseAnimation';

interface Row {
  element: HTMLElement;
  slide?: ManagedAnimation;
}

// Svelte's animate: directive takes exiting rows out of flow. Keep them in
// the list so one fold moves everything below it, including other projects.
// Only a change of order among surviving rows needs a measured slide.
export function createSidebarMotion<T>(items: () => readonly T[], key: (item: T) => string, gap: number) {
  const mounted = new Map<string, Row>();

  function track(id: string) {
    return (element: HTMLElement) => {
      const row: Row = { element };
      mounted.set(id, row);
      return () => {
        row.slide?.release();
        mounted.delete(id);
      };
    };
  }

  $effect.pre(() => {
    const rows = items();
    if (motionReduced()) return;
    let previous: HTMLElement | undefined;
    for (const item of rows) {
      const next = mounted.get(key(item))?.element;
      if (!next || next.inert) continue;
      if (previous && (previous.compareDocumentPosition(next) & Node.DOCUMENT_POSITION_PRECEDING)) {
        slide(rows, next.parentElement!);
        break;
      }
      previous = next;
    }
  });

  function slide(items: readonly T[], list: HTMLElement): void {
    // A thread and its project can move in one update. Measure each
    // row relative to its own list, below any separator that can
    // appear or disappear at the new index.
    const origin = list.getBoundingClientRect().top;
    const moves: { row: Row; anchor: Element; y: number }[] = [];
    for (const item of items) {
      const row = mounted.get(key(item));
      if (!row || row.element.inert) continue;
      const anchor = row.element.querySelector('[data-sidebar-motion-anchor]')!;
      moves.push({ row, anchor, y: anchor.getBoundingClientRect().top - origin });
    }
    // Read the current painted positions before interrupting a previous
    // slide. Read all destinations after the keyed each has moved the rows.
    for (const { row } of moves) row.slide?.release();
    $effect(() => {
      const top = list.getBoundingClientRect().top;
      for (const move of moves) move.y -= move.anchor.getBoundingClientRect().top - top;
      for (const { row, y } of moves) {
        if (!y) continue;
        // Animate the offset in app.css. Animating transform directly gives
        // each crossed row its own compositor layer in Chromium and WebView.
        row.element.setAttribute('data-sidebar-sliding', '');
        row.slide = animateAndRelease(row.element,
          { '--sidebar-slide': [`${y}px`, '0px'] },
          { duration: 180, easing: 'cubic-bezier(0.22, 0.61, 0.36, 1)' },
          () => {
            row.element.removeAttribute('data-sidebar-sliding');
            row.slide = undefined;
          },
        );
      }
    });
  }

  // Svelte requests transition options in row order, then builds the
  // keyframes. Give members of a fold consecutive portions of one reveal
  // so only its moving edge clips text. Reversals reuse the same options.
  let batch: { group: string; leaving: boolean; count: number } | undefined;
  function reveal(element: HTMLElement, group: string | null): TransitionConfig {
    if (motionReduced()) return { duration: 0 };
    if (group && (batch?.group !== group || batch.leaving !== element.inert)) {
      if (!batch) queueMicrotask(() => { batch = undefined; });
      batch = { group, leaving: element.inert, count: 0 };
    }
    const fold = group ? batch : undefined;
    const index = fold ? fold.count++ : 0;
    return {
      duration: 200,
      easing: sineInOut,
      css: (t) => {
        const part = fold ? Math.max(0, Math.min(1, t * fold.count - index)) : t;
        return `display: grid; grid-template-rows: minmax(0, ${part}fr); align-items: start;
          overflow: clip; margin-bottom: ${(part - 1) * gap}px; opacity: ${part * part};`;
      },
    };
  }

  return { track, reveal };
}

/**
 * Fades a surface in with a short slide as it replaces another: the docked
 * sidebar, the rail, the peek, the search field. Opacity and transform only,
 * so the layout settles in one step and nothing beside it moves again. What
 * the component first mounts with does not animate.
 */
export function createSurfaceEnter(from: 'left' | 'above'): (node: HTMLElement) => (() => void) | undefined {
  let mounted = false;
  onMount(() => { mounted = true; });
  return (node) => {
    if (!mounted || untrack(motionReduced)) return undefined;
    return animateAndRelease(node, {
      opacity: [0, 1],
      transform: [from === 'left' ? 'translateX(-8px)' : 'translateY(-4px)', 'none'],
    }, { duration: 140, easing: 'cubic-bezier(0.22, 0.61, 0.36, 1)' }).release;
  };
}
