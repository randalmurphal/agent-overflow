<svelte:options runes />

<script lang="ts">
  // Thin horizontal rule between menu groups. Pure visual — no props.
  // role="separator" keeps AT consumers from announcing it as a focus
  // target.
</script>

<div
  role="separator"
  aria-orientation="horizontal"
  class="my-1 border-t border-border"
  data-menu-divider
></div>
