<script lang="ts">
  interface Props {
    trigger: number;
    shouldThrow?: boolean;
    onFirstEffect?: () => void;
    label?: string;
    showBlock?: boolean;
  }

  let {
    trigger,
    shouldThrow = false,
    onFirstEffect,
    label = 'item',
    showBlock = true,
  }: Props = $props();

  const text = $derived(`${label}:${trigger}`);

  $effect(() => {
    void trigger;
    if (shouldThrow) {
      onFirstEffect?.();
      throw new Error('batch-throw-cleanup probe failure');
    }
  });
</script>

<div data-testid="batch-throw-root">
  {#if showBlock}
    <span data-testid="batch-throw-leaf">{text}</span>
  {/if}
</div>
