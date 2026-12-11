<script lang="ts">
  // The single row-hover affordance. A normal thread gets Archive; a
  // terminal thread gets Delete (terminals aren't archivable — there's
  // nothing to keep). The parent passes exactly one callback and this
  // renders the matching button, so the row stays a thin shell.
  import Archive from '@lucide/svelte/icons/archive';
  import X from '@lucide/svelte/icons/x';
  import { iconBoxStyle } from '../primitives/iconBox';
  import { resolveLucideMask } from '../primitives/lucideIconMask';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import type { EntityScopeGrant } from '../../transport/scopes';

  let {
    onArchive,
    onDelete,
    grant = 'granted',
  }: {
    onArchive?: (e: MouseEvent) => void;
    onDelete?: (e: MouseEvent) => void;
    /** Whether the session holds the write; without it the button stays, inert, and says why. */
    grant?: EntityScopeGrant;
  } = $props();

  let disabled = $derived(grant !== 'granted');
  let isDelete = $derived(Boolean(onDelete));
  let handler = $derived(onDelete ?? onArchive);
  let label = $derived(isDelete ? 'Delete Terminal' : 'Archive Thread');
  let iconMask = $derived(resolveLucideMask(isDelete ? X : Archive, 2));

  const btnClass =
    'flex items-center justify-center h-5 w-5 rounded-[var(--radius-field)] shrink-0 ' +
    'cursor-pointer text-fg-subtle hover:text-fg hover:bg-surface-2/40 ' +
    'focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent/40';
</script>

{#if handler}
  <button
    type="button"
    onclick={handler}
    {disabled}
    data-testid={isDelete ? 'thread-row-delete' : 'thread-row-archive'}
    class={btnClass}
    aria-label={label}
    title={grantBlockedTitle(grant) ?? label}
  >
    {#if iconMask}
      <span
        aria-hidden="true"
        style={iconBoxStyle(12)}
        class="lucide-icon lucide {iconMask?.maskClass ?? ''} {iconMask?.nameClass ?? ''} inline-block shrink-0 opacity-90"
      ></span>
    {:else if isDelete}
      <X size={12} strokeWidth={2} class="inline-block shrink-0 opacity-90" />
    {:else}
      <Archive size={12} strokeWidth={2} class="inline-block shrink-0 opacity-90" />
    {/if}
  </button>
{/if}
