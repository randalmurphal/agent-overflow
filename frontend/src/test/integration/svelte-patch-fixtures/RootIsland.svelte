<script lang="ts">
  // A mounted island with its own state, as a CompactBlocks island is.
  let { label }: { label: string } = $props();
  let count = $state(0);
  export function bump(): void {
    count += 1;
  }
</script>

<span data-island={label}>{count}</span>
