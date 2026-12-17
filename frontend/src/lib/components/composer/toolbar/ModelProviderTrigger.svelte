<script lang="ts">
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import Icon from '../../primitives/Icon.svelte';
  import { composerTriggerClasses } from '../triggerClasses';
  import ProviderIcon from '../../shared/ProviderIcon.svelte';
  import { chordHintForCommand } from '../../../stores/keybindings.svelte';

  interface Props {
    buttonEl: HTMLButtonElement | undefined;
    open: boolean;
    disabled: boolean;
    provider: string;
    modelLabel: string;
    effortLabel?: string;
    contextChip?: string;
    titleDetail?: string;
    onClick: () => void;
    onPreload?: () => void;
  }

  let {
    buttonEl = $bindable(),
    open,
    disabled,
    provider,
    modelLabel,
    effortLabel = '',
    contextChip = '',
    titleDetail = '',
    onClick,
    onPreload,
  }: Props = $props();

  let modelChordHint = $derived(chordHintForCommand('composer.picker.model'));
  let effortChordHint = $derived(chordHintForCommand('composer.picker.effort'));
  let fullTitle = $derived.by(() => {
    const parts = [`Model: ${modelLabel}`];
    if (effortLabel) parts.push(`Effort: ${effortLabel}`);
    if (contextChip) parts.push(`Context: ${contextChip}`);
    if (titleDetail) parts.push(titleDetail);
    const chords = [modelChordHint, effortChordHint].filter(Boolean).join(' / ');
    return chords ? `${parts.join(' · ')} (${chords})` : parts.join(' · ');
  });
</script>

<button
  bind:this={buttonEl}
  type="button"
  onclick={onClick}
  onpointerenter={onPreload}
  onfocus={onPreload}
  {disabled}
  aria-haspopup="menu"
  aria-expanded={open}
  title={fullTitle}
  aria-label={fullTitle}
  data-provider={provider}
  data-composer-toolbar-model
  data-testid="composer-model-menu-trigger"
  class="{composerTriggerClasses} pl-1 compact:pl-1 compact:pr-1 disabled:!opacity-100 disabled:*:opacity-60"
>
  <ProviderIcon {provider} size={13} />
  <span data-model-detail class="truncate max-w-[200px] text-fg">{modelLabel}</span>
  {#if effortLabel}
    <span
      class="shrink-0 text-fg-muted"
      data-model-detail
      data-testid="composer-effort-label"
    >{effortLabel}</span>
  {/if}
  {#if contextChip}
    <span
      class="shrink-0 rounded-[var(--radius-field)] bg-surface-2/80 px-1 py-px text-[0.625rem] font-medium leading-tight text-fg-muted"
      data-model-detail
      data-testid="composer-context-chip"
    >{contextChip}</span>
  {/if}
  <span class="flex shrink-0" data-composer-toolbar-model-chevron>
    <Icon icon={ChevronDown} size={12} strokeWidth={2} class="opacity-60" />
  </span>
</button>

<style>
  /* Key off the input width so split panes and phones share a layout. */
  @container input (width < 28rem) {
    [data-composer-toolbar-model] {
      gap: 0.25rem;
    }
  }
</style>
