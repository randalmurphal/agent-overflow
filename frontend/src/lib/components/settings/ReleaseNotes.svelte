<script lang="ts">
  // A release's notes as a disclosure, shared by the in-app updater, a
  // supervised machine's offer and the version picker. The notes are the
  // feed's text, shown as published. `onOpen` lets a host load them the
  // first time the disclosure opens; `children` says why there are none yet
  // (loading, an error, none published) and renders only while `notes` is
  // empty.
  import type { Snippet } from 'svelte';
  import { DISCLOSURE_SUMMARY_CLASS } from './styles';

  interface Props {
    label: string;
    notes: string;
    onOpen?: () => void;
    testId?: string;
    children?: Snippet;
  }

  const { label, notes, onOpen, testId, children }: Props = $props();

  function onToggle(e: Event & { currentTarget: EventTarget & HTMLDetailsElement }): void {
    if (e.currentTarget.open) onOpen?.();
  }
</script>

<details class="text-[0.71875rem] text-fg-muted" ontoggle={onToggle} data-testid={testId}>
  <summary class={DISCLOSURE_SUMMARY_CLASS}>{label}</summary>
  {#if notes}
    <pre
      class="mt-2 max-h-60 overflow-y-auto whitespace-pre-wrap font-sans leading-relaxed">{notes}</pre>
  {:else if children}
    <div class="mt-2">{@render children()}</div>
  {/if}
</details>
