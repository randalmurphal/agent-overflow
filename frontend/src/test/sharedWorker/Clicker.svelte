<!-- A button whose click Svelte delegates: mounting it adds Svelte's
     delegated click listener to its target and to the document. -->
<script lang="ts">
  let { onclick }: { onclick: () => void } = $props();
</script>

<button type="button" {onclick}>click</button>
