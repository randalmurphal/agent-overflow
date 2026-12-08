<script lang="ts">
  // Mounts two islands from inside an effect, as CompactBlocks' reconcile
  // effect does, and keeps them when the effect runs again.
  import { mount } from 'svelte';
  import RootIsland from './RootIsland.svelte';

  interface Props {
    revision: () => number;
    islands: { bump(): void }[];
  }
  let { revision, islands }: Props = $props();
  let target: HTMLElement | undefined = $state();

  $effect(() => {
    revision();
    if (!target || islands.length > 0) return;
    for (const label of ['first', 'second']) {
      islands.push(mount(RootIsland, { target, props: { label } }));
    }
  });
</script>

<div bind:this={target}></div>
