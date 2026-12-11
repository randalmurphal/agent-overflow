<script lang="ts">
  import { isLocalEnter } from '../../utils/localEnter';
  // Menu row that expands a nested Popover+Menu on hover / ArrowRight.
  // The child menu re-uses the Menu primitive so arrow-nav, typeahead,
  // and tabindex rules all come for free inside the submenu.
  //
  // Hover delay (150ms) prevents the submenu from thrashing open when
  // the user's cursor passes over this row on its way somewhere else.
  // The same delay applies to close so diagonal pointer paths between
  // the trigger and the open submenu don't flicker.

  import { onDestroy, type Snippet } from 'svelte';
  import { createLifetime } from '../../utils/lifetime';
  import Popover from './Popover.svelte';
  import Menu from './Menu.svelte';
  import {
    popoverCloseRestoresFocus,
    type PopoverCloseReason,
  } from '../../utils/popoverOwnership';

  interface Props {
    label: string;
    icon?: Snippet;
    children: Snippet;
    disabled?: boolean;
  }

  let { label, icon, children, disabled = false }: Props = $props();

  let buttonEl: HTMLButtonElement | undefined = $state(undefined);
  let open = $state(false);
  // Owns the hover timers, so neither fires after unmount.
  const life = createLifetime();
  onDestroy(life.dispose);
  let openTimer: (() => void) | null = null;
  let closeTimer: (() => void) | null = null;

  const HOVER_DELAY_MS = 150;

  function cancelTimers(): void {
    openTimer?.();
    openTimer = null;
    closeTimer?.();
    closeTimer = null;
  }

  function scheduleOpen(): void {
    if (disabled) return;
    if (open) return;
    closeTimer?.();
    closeTimer = null;
    if (openTimer) return;
    openTimer = life.timeout(() => {
      openTimer = null;
      open = true;
    }, HOVER_DELAY_MS);
  }

  function scheduleClose(): void {
    openTimer?.();
    openTimer = null;
    if (!open) return;
    if (closeTimer) return;
    closeTimer = life.timeout(() => {
      closeTimer = null;
      open = false;
    }, HOVER_DELAY_MS);
  }

  function openImmediate(): void {
    if (disabled) return;
    cancelTimers();
    open = true;
  }

  function closeImmediate(): void {
    cancelTimers();
    open = false;
  }

  function handlePointerEnter(): void {
    scheduleOpen();
  }

  function handlePointerLeave(): void {
    scheduleClose();
  }

  function handleKeydown(e: KeyboardEvent): void {
    if (disabled) return;
    const isPlainL = e.key === 'l' && !e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey;
    const isPlainH = e.key === 'h' && !e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey;
    if (e.key === 'ArrowRight' || isPlainL || e.key === ' ' || isLocalEnter(e)) {
      e.preventDefault();
      e.stopPropagation();
      openImmediate();
      return;
    }
    if (e.key === 'ArrowLeft' || isPlainH) {
      if (open) {
        e.preventDefault();
        e.stopPropagation();
        closeImmediate();
      }
      return;
    }
    if (e.key === 'Escape' && open) {
      // Close the submenu first; don't let the parent menu also see
      // this Escape (which would close the whole menu stack).
      e.preventDefault();
      e.stopPropagation();
      closeImmediate();
      buttonEl?.focus({ preventScroll: true });
    }
  }

  function handleSubmenuKeydown(e: KeyboardEvent): void {
    const isPlainH = e.key === 'h' && !e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey;
    if (e.key === 'ArrowLeft' || isPlainH) {
      e.preventDefault();
      e.stopPropagation();
      closeImmediate();
      buttonEl?.focus({ preventScroll: true });
    }
  }

  function handleSubmenuPointerEnter(): void {
    // Cursor entered the open submenu — cancel any pending close so the
    // submenu stays up while the user hovers over it.
    closeTimer?.();
    closeTimer = null;
  }

  function handleSubmenuPointerLeave(): void {
    scheduleClose();
  }

  function handlePopoverClose(reason?: PopoverCloseReason): void {
    closeImmediate();
    // On explicit dismissals, return focus to the trigger so parent
    // Menu's roving tabindex picks up where the user left off. A close
    // the user caused by engaging something else (outside click, the
    // trigger scrolling away) leaves focus where they put it — and the
    // restore never scrolls, so a trigger carried out of the pane strip
    // can't snap the strip back. (This lives in primitives/, so it can't
    // use panes/' restorePickerFocus; the gate is the shared predicate.)
    if (!popoverCloseRestoresFocus(reason)) return;
    buttonEl?.focus({ preventScroll: true });
  }

  // Bubbled menuitem-select from a descendant item inside the submenu
  // closes the submenu. The parent menu's own dismissal belongs to its
  // caller, which closes it from the item's onSelect.
  // The custom event isn't part of HTML's typed handler list, so we
  // attach it via addEventListener on the wrapper.
  function closeOnInnerSelect(node: HTMLDivElement): () => void {
    const life = createLifetime();
    life.listen(node, 'menuitem-select', () => closeImmediate());
    return life.dispose;
  }
</script>

<!-- svelte-ignore a11y_click_events_have_key_events — onkeydown is handled -->
<button
  bind:this={buttonEl}
  type="button"
  role="menuitem"
  aria-haspopup="menu"
  aria-expanded={open}
  aria-disabled={disabled ? 'true' : undefined}
  data-menuitem
  data-submenu-trigger
  tabindex={-1}
  onclick={openImmediate}
  onkeydown={handleKeydown}
  onpointerenter={handlePointerEnter}
  onpointerleave={handlePointerLeave}
  class={[
    'w-full flex items-center gap-2 px-3 py-1.5 text-sm text-left text-text-primary',
    'cursor-pointer select-none',
    'focus-visible:outline-none',
    'hover:bg-surface-2/60 focus:bg-surface-2/60',
    disabled ? 'opacity-50 cursor-not-allowed hover:bg-transparent focus:bg-transparent' : '',
  ].join(' ')}
>
  {#if icon}
    <span class="flex h-4 w-4 items-center justify-center text-text-secondary" aria-hidden="true">
      {@render icon()}
    </span>
  {/if}
  <span class="flex-1 truncate">{label}</span>
  <span class="text-text-secondary/70" aria-hidden="true">&#9656;</span>
</button>

<Popover
  anchor={buttonEl}
  {open}
  onClose={handlePopoverClose}
  placement="right-start"
  offset={2}
  role="none"
>
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div
    {@attach closeOnInnerSelect}
    onkeydown={handleSubmenuKeydown}
    onpointerenter={handleSubmenuPointerEnter}
    onpointerleave={handleSubmenuPointerLeave}
  >
    <Menu ariaLabel={label} onClose={handlePopoverClose}>
      {@render children()}
    </Menu>
  </div>
</Popover>
