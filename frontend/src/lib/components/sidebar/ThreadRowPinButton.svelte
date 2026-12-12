<script lang="ts">
  // Per-row pin/unpin affordance for ThreadRow.
  // Sits in the row's leading pin slot (the gutter between the project rail
  // and the row content). Pinned state is rendered at rest as a filled pin;
  // unpinned rows reveal an outlined pin only on row hover or keyboard focus
  // so the gutter reads empty until the user signals intent. Keyboard reveal
  // keys off `group-data-[row-focus-visible]/thread-row` (stamped by ThreadRow
  // from `:focus-visible` on focusin), NOT `:focus-within` and NOT `:has()`.
  //
  // The WRITES are props: the row hands closures over threadRowActions.
  // This component owns the affordance, never the entity.

  import Pin from '@lucide/svelte/icons/pin';
  import { iconBoxStyle } from '../primitives/iconBox';
  import { resolveLucideMask } from '../primitives/lucideIconMask';
  import { PIN_GROUP_BACK } from '../../stores/threadRowActions';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import type { EntityScopeGrant } from '../../transport/scopes';

  interface Props {
    isPinned: boolean;
    pinGroup?: number;
    /** Pin ⇄ unpin. The owner picks the direction from `isPinned`. */
    onToggle: () => void;
    /** Right-click on a pinned affordance: front burner ⇄ back burner. */
    onCycleBurner: () => void;
    /** Whether the session holds `threads:operate` for the row's computer.
     *  Without it the affordance stays where it is, inert, and says why. */
    grant?: EntityScopeGrant;
  }

  let {
    isPinned,
    pinGroup,
    onToggle,
    onCycleBurner,
    grant = 'granted',
  }: Props = $props();

  let disabled = $derived(grant !== 'granted');

  let isBackBurner = $derived(isPinned && pinGroup === PIN_GROUP_BACK);
  let label = $derived(isPinned ? 'Unpin Thread' : 'Pin Thread');
  // The hover text teaches the right-click burner toggle, which nothing
  // else on screen reveals.
  let hoverText = $derived(
    grantBlockedTitle(grant)
      ?? (!isPinned
        ? 'Pin Thread\nOnce pinned, right-click toggles front/back burner'
        : `Unpin Thread\nRight-click to move to ${isBackBurner ? 'front' : 'back'} burner`),
  );

  const pinMask = resolveLucideMask(Pin, 2);

  function handleToggle(e: MouseEvent): void {
    e.stopPropagation();
    onToggle();
  }

  function handleContextMenu(e: MouseEvent): void {
    // An unpinned affordance keeps the row's normal context menu. Once
    // pinned, right-click is the direct two-tier toggle promised by the
    // pin control itself.
    if (!isPinned || disabled) return;
    e.preventDefault();
    e.stopPropagation();
    onCycleBurner();
  }
</script>

<button
  type="button"
  onclick={handleToggle}
  oncontextmenu={handleContextMenu}
  {disabled}
  data-testid="thread-row-pin"
  data-pin-group={isPinned ? (isBackBurner ? 'back' : 'front') : undefined}
  aria-label={label}
  aria-pressed={isPinned}
  title={hoverText}
  class={
    'flex items-center justify-center h-4 w-4 rounded-[var(--radius-field)] shrink-0 cursor-pointer ' +
    'hover:text-fg hover:bg-surface-2/40 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent/40 ' +
    'transition-opacity duration-150 ' +
    (isPinned
      ? `${isBackBurner ? 'text-fg-muted' : 'text-accent'} opacity-100 pointer-events-auto`
      : 'text-fg-subtle opacity-0 pointer-events-none group-hover/thread-item:opacity-100 group-hover/thread-item:pointer-events-auto group-data-[row-focus-visible]/thread-row:opacity-100 group-data-[row-focus-visible]/thread-row:pointer-events-auto')
  }
>
  {#if pinMask}
    <span
      aria-hidden="true"
      style={iconBoxStyle(12)}
      class="lucide-icon lucide {pinMask?.maskClass ?? ''} {pinMask?.nameClass ?? 'lucide-pin'} inline-block shrink-0 {isPinned ? 'opacity-100 fill-current' : 'opacity-90'}"
    ></span>
  {:else}
    <Pin size={12} strokeWidth={2} class="inline-block shrink-0 {isPinned ? 'opacity-100 fill-current' : 'opacity-90'}" />
  {/if}
</button>
