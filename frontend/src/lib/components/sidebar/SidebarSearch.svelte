<script lang="ts">
  // Sidebar search input. Drives the shared threadFilter store;
  // `Sidebar.svelte` decides when the field shows. The shortcut pill on the
  // right is a live hint: it reads the configured chord for
  // `sidebar.focus-search`, so user rebinds in Settings flow through without
  // a reload, and it disappears when that command is unbound. It shows only
  // while the platform modifier is held, the way the thread rows' jump pills
  // do: a chord standing in the field at rest is chrome, and on a phone it
  // names a key that does not exist.

  import { onDestroy, onMount } from 'svelte';
  import Search from '@lucide/svelte/icons/search';
  import X from '@lucide/svelte/icons/x';
  import {
    getThreadFilterQuery,
    setThreadFilterQuery,
  } from '../../stores/threadFilter.svelte';
  import { chordHintForCommand } from '../../stores/keybindings.svelte';
  import { getJumpHintsVisible, subscribeJumpHints } from '../../stores/keyboardModifiers.svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import { createLifetime } from '../../utils/lifetime';
  import Icon from '../primitives/Icon.svelte';
  import Kbd from '../primitives/Kbd.svelte';

  onDestroy(subscribeJumpHints());

  interface Props {
    /** Focus came into the field or left it. The window losing focus is not
     *  a leave: the browser puts it back in the field. */
    onFocusWithin?: (within: boolean) => void;
  }

  let { onFocusWithin }: Props = $props();

  // Read from handlers and `focus` alone.
  let rootEl: HTMLDivElement | undefined;
  let searchEl: HTMLInputElement | undefined;
  let query = $derived(getThreadFilterQuery());
  let searchShortcut = $derived(chordHintForCommand('sidebar.focus-search'));

  export function focus(): void {
    searchEl?.focus();
  }

  // A press outside takes focus at its mousedown, before its click, and
  // putting the field away then would move the list under the pointer and
  // lose the click. So a leave made by a press is told once the press has
  // ended. Mouse events, not pointer ones: a tap sends its mousedown after
  // its pointerup.
  let pressed = false;
  let leftInPress = false;
  onMount(() => {
    const life = createLifetime();
    const endPress = (): void => {
      pressed = false;
      if (!leftInPress) return;
      leftInPress = false;
      // The click follows the mouseup in the same task.
      life.timeout(() => {
        if (!rootEl?.contains(document.activeElement)) onFocusWithin?.(false);
      }, 0);
    };
    life.listen(window, 'mousedown', () => { pressed = true; }, true);
    life.listen(window, 'mouseup', endPress, true);
    // A press that became a drag has no mouseup, and one the window lost
    // focus under may have none here.
    life.listen(window, 'pointercancel', endPress, true);
    life.listen(window, 'dragend', endPress, true);
    life.listen(window, 'blur', endPress);
    return life.dispose;
  });

  function handleBlur(event: FocusEvent): void {
    if (!document.hasFocus()) return;
    if (event.relatedTarget instanceof Node && rootEl?.contains(event.relatedTarget)) return;
    if (pressed) leftInPress = true;
    else onFocusWithin?.(false);
  }

  // Escape leaves the search, filter and all; the sidebar's own handler
  // then puts the field, or the peek it is in, away.
  function handleKeydown(event: KeyboardEvent): void {
    if (event.key !== 'Escape' || isImeComposingEvent(event) || isCompactLayout()) return;
    setThreadFilterQuery('');
  }

  function handleInput(e: Event): void {
    setThreadFilterQuery((e.target as HTMLInputElement).value);
  }

  function handleClear(): void {
    setThreadFilterQuery('');
    searchEl?.focus();
  }
</script>

<!-- Outer padding belongs to the row Sidebar.svelte puts the field in. -->
<div bind:this={rootEl} class="min-w-0 flex-1">
  <div class="relative">
    <span
      class="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 flex items-center text-fg-hint"
      aria-hidden="true"
    >
      <Icon icon={Search} size={13} strokeWidth={2} class="opacity-70" />
    </span>
    <input
      bind:this={searchEl}
      type="search"
      value={query}
      oninput={handleInput}
      onfocus={() => onFocusWithin?.(true)}
      onblur={handleBlur}
      onkeydown={handleKeydown}
      placeholder="Search Projects & Threads…"
      aria-label="Search Projects and Threads"
      data-testid="sidebar-thread-search"
      class="w-full rounded-[var(--radius-control)] border border-border-subtle bg-surface-0/60 pl-8 pr-14 py-1.5 text-[0.75rem] compact:text-base compact:py-2 text-fg placeholder:text-fg-hint focus:outline-none focus:border-border focus-visible:ring-2 focus-visible:ring-accent/40 transition-colors"
    />
    {#if query.length > 0}
      <button
        type="button"
        onclick={handleClear}
        onblur={handleBlur}
        aria-label="Clear Search"
        data-testid="sidebar-thread-search-clear"
        class="absolute right-2 top-1/2 -translate-y-1/2 flex h-5 w-5 compact:h-9 compact:w-9 compact:right-1 items-center justify-center rounded-[var(--radius-field)] text-fg-subtle hover:text-fg hover:bg-surface-2/40 cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 transition-colors"
      >
        <Icon icon={X} size={12} strokeWidth={2.5} class="opacity-90" />
      </button>
    {:else if searchShortcut && getJumpHintsVisible()}
      <span
        class="absolute right-2 top-1/2 -translate-y-1/2 pointer-events-none select-none"
        aria-hidden="true"
        data-testid="sidebar-thread-search-kbd"
      >
        <Kbd>{searchShortcut}</Kbd>
      </span>
    {/if}
  </div>
</div>
