<script lang="ts">
  import Mermaid from '../../../markdown/render/elements/Mermaid.svelte';
  import type { Tokens } from '../../../markdown';
  import { readMermaidRenderedHeight, writeMermaidRenderedHeight } from './renderedHeightCache';
  import { rememberRenderedHeight } from './renderedHeightMeasurement';

  let { token, id }: { token: Tokens.Code; id: string } = $props();
  const reserved = $derived(readMermaidRenderedHeight(token.text));
  let ready = $state(false);

  function rendered(result: HTMLDivElement) {
    ready = true;
    return rememberRenderedHeight(result, token.text, writeMermaidRenderedHeight);
  }
</script>

<div
  class="mermaid streamdown-mermaid-host mermaid-host-with-fallback"
  class:mermaid-rendered={ready}
  data-reading-anchor-reflow
  data-mermaid-source={token.text}
  data-find-skip
  style:min-height={!ready && reserved ? `${reserved}px` : null}
  onclickcapture={(e: MouseEvent) => {
    if (!(e.target instanceof Element)) return;
    if (!e.target.closest('[aria-label="Toggle expand"]')) return;
    e.stopPropagation();
    e.preventDefault();
    const wrapper = e.currentTarget as HTMLElement;
    const svg = wrapper.querySelector('svg[data-mermaid-svg]');
    if (svg) {
      document.dispatchEvent(
        new CustomEvent('diagram-expand', { detail: { html: svg.outerHTML } }),
      );
    }
  }}
>
  {#if !ready && !reserved}
    <pre class="mermaid-source-fallback" aria-hidden="true">{token.text}</pre>
  {/if}
  <Mermaid {token} {id} {rendered} />
</div>

<style>
  .mermaid-host-with-fallback {
    display: grid;
  }
  .mermaid-source-fallback {
    grid-area: 1 / 1;
    margin: 0;
  }
  .mermaid-host-with-fallback > :global([data-streamdown-mermaid]) {
    grid-area: 1 / 1;
    align-self: start;
  }
  .mermaid-host-with-fallback:not(.mermaid-rendered) > :global([data-streamdown-mermaid]) {
    visibility: hidden;
  }
</style>
