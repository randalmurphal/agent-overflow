<script lang="ts">
  // The effect of startSameBatchCycle (flushCapCycles.svelte.ts): it reads
  // and re-dirties one source synchronously.
  let { onRun }: { onRun: () => void } = $props();
  let n = $state(0);
  $effect(() => {
    void n;
    onRun();
    n += 1;
  });
</script>
