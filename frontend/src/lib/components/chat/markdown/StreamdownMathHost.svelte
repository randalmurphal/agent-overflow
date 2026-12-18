<script lang="ts">
  import Math from '../../../markdown/render/elements/Math.svelte';
  import type { ComponentProps } from 'svelte';
  import { readMathRenderedHeight, writeMathRenderedHeight } from './renderedHeightCache';
  import { rememberRenderedHeight } from './renderedHeightMeasurement';

  let { token, id }: Pick<ComponentProps<typeof Math>, 'token' | 'id'> = $props();
  const reserved = $derived(readMathRenderedHeight(token.text));
  let ready = $state(false);

  function rendered(result: HTMLDivElement) {
    ready = true;
    return rememberRenderedHeight(result, token.text, writeMathRenderedHeight);
  }
</script>

{#if token.isInline}
  <span class="math-inline" data-math-source={token.text} data-find-skip>
    <Math {token} {id} />
  </span>
{:else}
  <div
    class="math-display math-host-with-fallback"
    class:math-rendered={ready}
    data-reading-anchor-reflow
    data-math-source={token.text}
    data-find-skip
    style:min-height={!ready && reserved ? `${reserved}px` : null}
  >
    {#if !ready && !reserved}
      <pre class="math-source-fallback" aria-hidden="true">{token.text}</pre>
    {/if}
    <Math {token} {id} {rendered} />
  </div>
{/if}

<style>
  .math-host-with-fallback {
    display: grid;
  }
  .math-source-fallback {
    grid-area: 1 / 1;
    margin: 0;
  }
  .math-host-with-fallback > :global([data-streamdown-block-math]) {
    grid-area: 1 / 1;
    align-self: start;
  }
  .math-host-with-fallback:not(.math-rendered) > :global([data-streamdown-block-math]) {
    visibility: hidden;
  }
</style>
