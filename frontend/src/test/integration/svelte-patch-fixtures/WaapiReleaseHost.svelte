<!-- Fixture for svelte-patch-waapi-release.test.ts: exercises intro/outro,
     zero-duration outro, nested outer/inner outros, tick transitions, and FLIP
     animations so every element.animate() created by Svelte's transitions.js
     can be audited for full WebKit release (cancel, effect, timeline, handlers). -->
<script lang="ts">
  type Mode = 'single' | 'zero-outro' | 'nested' | 'tick' | 'flip';

  let {
    mode,
    getVisible,
    getItems = () => [],
    onEvent,
  }: {
    mode: Mode;
    getVisible: () => boolean;
    getItems?: () => number[];
    onEvent?: (name: string) => void;
  } = $props();

  function cssFade(_node: Element, params?: { duration?: number }) {
    return {
      duration: params?.duration ?? 120,
      css: (t: number) => `opacity: ${t};`,
    };
  }

  function tickFade(_node: Element) {
    return {
      duration: 120,
      tick: (t: number) => {
        onEvent?.(`tick:${t}`);
      },
    };
  }

  function rowFlip(
    _node: Element,
    { from, to }: { from: DOMRect; to: DOMRect },
  ) {
    const dy = from.top - to.top;
    return {
      duration: 120,
      css: (_t: number, u: number) => `transform: translateY(${u * dy}px);`,
    };
  }
</script>

{#if mode === 'single'}
  {#if getVisible()}
    <div
      data-id="single"
      transition:cssFade={{ duration: 120 }}
      onintrostart={() => onEvent?.('introstart')}
      onintroend={() => onEvent?.('introend')}
      onoutrostart={() => onEvent?.('outrostart')}
      onoutroend={() => onEvent?.('outroend')}
    >single</div>
  {/if}
{:else if mode === 'zero-outro'}
  {#if getVisible()}
    <div
      data-id="zero"
      out:cssFade={{ duration: 0 }}
      onoutroend={() => onEvent?.('outroend')}
    >zero</div>
  {/if}
{:else if mode === 'nested'}
  {#if getVisible()}
    <div data-id="outer" transition:cssFade={{ duration: 160 }}>
      <div data-id="inner" transition:cssFade={{ duration: 100 }}>nested</div>
    </div>
  {/if}
{:else if mode === 'tick'}
  {#if getVisible()}
    <div data-id="tick" transition:tickFade>tick</div>
  {/if}
{:else if mode === 'flip'}
  <ul>
    {#each getItems() as item (item)}
      <li animate:rowFlip out:cssFade data-id={item}>{item}</li>
    {/each}
  </ul>
{/if}
