<script lang="ts">
  import { SPLIT_KEY_STEP_PX, type SplitWidth } from './splitWidth.svelte';
  import { createLifetime } from '../../utils/lifetime';

  // The handle on the list column's trailing edge: drag it, or focus it
  // and use the arrow keys (Home and End for the narrowest and widest the
  // body allows); a double click returns to the page's initial width. Both
  // paths set the width through the column's one clamp. A page renders it
  // only while the detail sits beside the list.

  interface Props {
    column: SplitWidth;
    testId: string;
  }

  let { column, testId }: Props = $props();

  function startDrag(event: PointerEvent): void {
    event.preventDefault();
    const handle = event.currentTarget as HTMLElement;
    const startX = event.clientX;
    const startWidth = column.width;
    handle.setPointerCapture(event.pointerId);
    const onMove = (move: PointerEvent) => {
      column.set(startWidth + (move.clientX - startX), false);
    };
    // The gesture owns its listeners and releases them when it ends.
    const gesture = createLifetime();
    const onEnd = () => {
      gesture.dispose();
      column.remember();
    };
    gesture.listen(handle, 'pointermove', onMove);
    gesture.listen(handle, 'pointerup', onEnd);
    gesture.listen(handle, 'pointercancel', onEnd);
  }

  function onKeydown(event: KeyboardEvent): void {
    const next = (() => {
      switch (event.key) {
        case 'ArrowLeft':
          return column.width - SPLIT_KEY_STEP_PX;
        case 'ArrowRight':
          return column.width + SPLIT_KEY_STEP_PX;
        case 'PageUp':
          return column.width - SPLIT_KEY_STEP_PX * 4;
        case 'PageDown':
          return column.width + SPLIT_KEY_STEP_PX * 4;
        case 'Home':
          return column.bounds.min;
        case 'End':
          return column.bounds.max;
        default:
          return null;
      }
    })();
    if (next === null) return;
    event.preventDefault();
    column.set(next);
  }
</script>

<!-- A focusable separator is an interactive widget (WAI-ARIA window splitter). -->
<!-- svelte-ignore a11y_no_noninteractive_tabindex, a11y_no_noninteractive_element_interactions -->
<div
  role="separator"
  tabindex="0"
  aria-orientation="vertical"
  aria-label="Resize the list"
  aria-valuenow={column.width}
  aria-valuemin={column.bounds.min}
  aria-valuemax={column.bounds.max}
  class="absolute inset-y-0 -right-0.5 z-10 w-1 cursor-col-resize hover:bg-accent/40 focus:outline-none focus-visible:bg-accent/60 active:bg-accent/60"
  data-testid={testId}
  onpointerdown={startDrag}
  ondblclick={() => column.reset()}
  onkeydown={onKeydown}
></div>
