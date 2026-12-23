<script lang="ts">
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import Icon from '../primitives/Icon.svelte';
  import type { Choice } from './choices';

  let {label,options,value,onchange}: {
    label: string; options: Choice[]; value: string; onchange: (id: string) => void;
  } = $props();
  let selected = $derived(options.find(option => option.id === value) ?? options[0]);
</script>

<div class="relative flex min-h-8 compact:min-h-10 items-center gap-2 rounded-[var(--radius-field)] border border-border-subtle bg-surface-1 px-2.5 text-xs text-fg focus-within:ring-2 focus-within:ring-accent hover:border-fg-hint">
  <span class="shrink-0">{selected.label}</span>
  <span class="ml-auto truncate text-fg-hint tabular-nums">{selected.note ?? ''}</span>
  <Icon icon={ChevronDown} size={13} />
  <select aria-label={label} {value} onchange={(event) => onchange(event.currentTarget.value)}
    class="absolute inset-0 h-full w-full cursor-pointer opacity-0 disabled:cursor-default">
    {#each options as option (option.id)}
      <option value={option.id}>{option.label}{option.note ? ' · ' + option.note : ''}</option>
    {/each}
  </select>
</div>
