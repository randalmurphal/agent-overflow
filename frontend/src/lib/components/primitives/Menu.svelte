<script lang="ts">
  // Semantic menu container. Owns keyboard navigation (arrows, j/k,
  // Home/End) and the roving-tabindex pattern so screen readers and
  // keyboard users land on the right item.
  //
  // The menu does NOT own a popover — callers pair it with a Popover when
  // the menu is a dropdown, or use it standalone for inline menus
  // (e.g. a settings pane). Separating the two keeps this primitive
  // reusable.
  //
  // No typeahead. Menus that need filtering use an explicit text input
  // (CommandPalette, UnifiedThreadPicker, MessageSearch). Single-letter
  // keystrokes route to vim-style nav (j/k) instead.

  import type { Snippet } from 'svelte';
  import { createLifetime } from '../../utils/lifetime';

  interface Props {
    ariaLabel: string;
    children: Snippet;
    onClose?: () => void;
    /**
     * Tailwind class controlling the menu's minimum width. Defaults to
     * 200px, which fits the descriptions / long paths most pickers in
     * the composer toolbar render. Pickers with only short labels
     * with only very short labels should pass a
     * tighter value so the popup doesn't look balloon-wide.
     */
    minWidthClass?: string;
    /** The most it may stand, in px; past it its rows scroll inside it. */
    maxHeight?: number;
    /**
     * The menu is part of a Popover that paints the panel (`panel`), beside
     * other content such as a find field: it paints no surface of its own.
     */
    embedded?: boolean;
    /**
     * False when a field beside the menu holds the keyboard (a find field
     * that moves into the rows with `focusFirst`): the first row is the tab
     * stop and takes no focus on mount. Default true.
     */
    takeFocus?: boolean;
  }

  let {
    ariaLabel,
    children,
    onClose,
    minWidthClass = 'min-w-[200px]',
    maxHeight,
    embedded = false,
    takeFocus = true,
  }: Props = $props();

  // Read by the keyboard handler and `focusFirst`.
  let containerEl: HTMLDivElement | undefined;

  // Return only enabled menuitems. Disabled items are visible for
  // context but skipped during keyboard navigation.
  function getItems(container: HTMLElement | undefined = containerEl): HTMLElement[] {
    if (!container) return [];
    const all = Array.from(
      container.querySelectorAll<HTMLElement>('[role="menuitem"], [role="menuitemcheckbox"]'),
    );
    return all.filter((el) => el.getAttribute('aria-disabled') !== 'true');
  }

  function setFocus(index: number, items: HTMLElement[]): void {
    if (items.length === 0) return;
    const clamped = ((index % items.length) + items.length) % items.length;
    // Roving tabindex: only the focused item is tab-stop 0; the rest get
    // -1 so Tab jumps out of the menu rather than through every item.
    for (const [i, el] of items.entries()) {
      el.tabIndex = i === clamped ? 0 : -1;
    }
    items[clamped].focus();
  }

  /** Moves the keyboard to the first enabled row; false when there is none. */
  export function focusFirst(): boolean {
    const items = getItems();
    setFocus(0, items);
    return items.length > 0;
  }

  function currentIndex(items: HTMLElement[]): number {
    const active = document.activeElement as HTMLElement | null;
    if (!active) return -1;
    return items.indexOf(active);
  }

  function handleKeydown(e: KeyboardEvent): void {
    const items = getItems();
    if (items.length === 0) return;
    const idx = currentIndex(items);

    // j/k mirror ArrowDown/ArrowUp when no modifier is held. With a
    // modifier they fall through so global chords (e.g. mod+j sidebar
    // cursor) still reach the window-level handler.
    const isPlainJ = e.key === 'j' && !e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey;
    const isPlainK = e.key === 'k' && !e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey;

    switch (e.key) {
      case 'ArrowDown':
        e.preventDefault();
        setFocus(idx < 0 ? 0 : idx + 1, items);
        return;
      case 'ArrowUp':
        e.preventDefault();
        setFocus(idx < 0 ? items.length - 1 : idx - 1, items);
        return;
      case 'Home':
        e.preventDefault();
        setFocus(0, items);
        return;
      case 'End':
        e.preventDefault();
        setFocus(items.length - 1, items);
        return;
      case 'Escape':
        if (onClose) {
          e.preventDefault();
          onClose();
        }
        return;
    }

    if (isPlainJ) {
      e.preventDefault();
      setFocus(idx < 0 ? 0 : idx + 1, items);
      return;
    }
    if (isPlainK) {
      e.preventDefault();
      setFocus(idx < 0 ? items.length - 1 : idx - 1, items);
      return;
    }
  }

  // Focus the first enabled menuitem on mount so keyboard users start
  // inside the menu without an extra Tab.
  //
  // Two wrinkles beyond the obvious `focus(0)` call:
  //
  // 1. The children snippet might hydrate synchronously OR async. The
  //    cold-cache ProviderModelsSubmenu mounts with a loading placeholder
  //    first and swaps to the real items after a binding round-trip. A one-shot queueMicrotask
  //    would see 0 items and bail — leaving no item at tabindex=0
  //    and breaking keyboard navigation. We watch the container with
  //    a MutationObserver so the first batch of real items picks up
  //    initial focus whenever it lands.
  //
  // 2. Svelte reconciles `tabindex={-1}` on every MenuItem re-render,
  //    which wipes the roving-0 assignment `setFocus` applied. Each
  //    render flushes through the same observer callback, so the
  //    roving 0 is re-asserted whenever items mount/change.
  let focusInitialized = false;
  function focusFirstItem(container: HTMLDivElement): () => void {
    const tryFocus = () => {
      if (focusInitialized) return;
      const items = getItems(container);
      if (items.length === 0) return;
      if (takeFocus) setFocus(0, items);
      else if (!container.contains(document.activeElement)) for (const [i, el] of items.entries()) el.tabIndex = i === 0 ? 0 : -1;
      focusInitialized = takeFocus;
    };

    queueMicrotask(tryFocus);

    // MutationObserver covers async-hydrated items. Once the first
    // focus lands, subsequent mutations don't re-steal focus because
    // `focusInitialized` is latched.
    const life = createLifetime();
    life.observe(new MutationObserver(tryFocus), container, { childList: true, subtree: true });
    life.add(() => {
      focusInitialized = false;
    });
    return life.dispose;
  }
</script>

<div
  bind:this={containerEl}
  {@attach focusFirstItem}
  role="menu"
  tabindex={-1}
  aria-orientation="vertical"
  aria-label={ariaLabel}
  onkeydown={handleKeydown}
  style:max-height={maxHeight === undefined ? undefined : `${maxHeight}px`}
  class="{maxHeight === undefined ? '' : 'overflow-y-auto overscroll-contain'} {embedded ? '' : 'bg-surface-1 border border-border-subtle rounded-[var(--radius-control)] shadow-menu compact:rounded-b-none compact:border-x-0 compact:border-b-0'} py-1 {minWidthClass} focus-visible:outline-none compact:w-full compact:max-w-none"
  data-menu
>
  {@render children()}
</div>
