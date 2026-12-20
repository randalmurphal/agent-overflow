<script lang="ts">
  // Terminal chips staged for the next send, each expandable to its full
  // captured output. Sibling of ComposerAttachmentRow: same slot in the
  // card, same "staged for this message" role.

  import { SvelteSet } from 'svelte/reactivity';
  import ComposerTerminalChip from './ComposerTerminalChip.svelte';
  import type { TerminalChip } from '../../types/draft';

  interface Props {
    chips: TerminalChip[];
    readOnly?: boolean;
    onRemove: (id: string) => void;
    /**
     * Hides the row without unmounting it, so which chips the user had
     * expanded survives a prompt taking over the composer card and
     * handing it back.
     */
    visible?: boolean;
  }

  let { readOnly = false, chips, onRemove, visible = true }: Props = $props();

  // Each chip reads only its own id, so toggling one chip re-renders only it.
  const expandedChips = new SvelteSet<string>();

  function handleToggleChip(id: string) {
    if (expandedChips.has(id)) {
      expandedChips.delete(id);
    } else {
      expandedChips.add(id);
    }
  }

  function handleRemoveChip(id: string) {
    expandedChips.delete(id);
    onRemove(id);
  }
</script>

{#if visible && chips.length > 0}
  <div
    class="flex flex-col gap-1 border-b border-border-subtle px-4 py-2"
    data-testid="terminal-chip-row"
  >
    {#each chips as chip (chip.id)}
      <ComposerTerminalChip
        {chip}
        expanded={expandedChips.has(chip.id)}
        onToggle={handleToggleChip}
        {readOnly}
        onRemove={handleRemoveChip}
      />
    {/each}
  </div>
{/if}
