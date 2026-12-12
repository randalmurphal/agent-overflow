<script lang="ts">
  import { iconBoxStyle } from './iconBox';
  import { resolveLucideMask, type LucideIconComponent } from './lucideIconMask';

  /*
   * Thin wrapper around @lucide/svelte icons. One place to set default
   * size/stroke/opacity so every icon in the UI reads at the same
   * weight and is legible against the ambient noise overlay.
   *
   * Callers pass the imported lucide component via the `icon` prop:
   *
   *   import Search from '@lucide/svelte/icons/search';
   *   <Icon icon={Search} size={14} />
   *
   * Resolves lucide mask-sprite metadata once per (icon, strokeWidth) so each
   * mounted <Icon> renders a single <span> directly (1 Svelte component instead
   * of 3: primitives/Icon -> lucide/<name> -> lucide/Icon), falling back to
   * mounting the passed component if a non-mask icon is ever provided.
   */
  interface Props {
    icon: LucideIconComponent;
    size?: number;
    strokeWidth?: number;
    class?: string;
  }

  let {
    icon: IconComponent,
    size = 16,
    strokeWidth = 2,
    class: className = '',
  }: Props = $props();

  const resolved = $derived(resolveLucideMask(IconComponent, strokeWidth));
</script>

{#if resolved}
  <span
    aria-hidden="true"
    style={iconBoxStyle(size)}
    class="lucide-icon lucide {resolved?.maskClass ?? ''} {resolved?.nameClass ?? ''} inline-block shrink-0 opacity-80 {className}"
  ></span>
{:else}
  <IconComponent {size} {strokeWidth} class="inline-block shrink-0 opacity-80 {className}" />
{/if}
