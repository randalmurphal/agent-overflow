<script lang="ts">
  // Renders a store's state cell and SvelteMap collection, for the browser
  // test of createStore (lib/utils/store.browser.test.ts).
  import type { SvelteMap } from 'svelte/reactivity';
  import type { Cell } from '../../lib/utils/store.svelte';

  let { label, rows }: { label: Cell<string>; rows: SvelteMap<string, string> } = $props();
</script>

<p data-testid="store-label">{label.current}</p>
<ul data-testid="store-rows">
  {#each [...rows] as [key, value] (key)}
    <li>{value}</li>
  {/each}
</ul>
