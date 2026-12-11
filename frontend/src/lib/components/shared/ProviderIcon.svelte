<script lang="ts">
  import antigravityIconUrl from '../primitives/brand/antigravity.png';
  import { maskIconStyle } from '../primitives/lucideIconMask';
  import { claudeMaskClass } from '../primitives/brand/ClaudeIcon.svelte';
  import { openaiMaskClass } from '../primitives/brand/OpenAIIcon.svelte';
  import { asProviderID } from '../../types/providers';

  let {
    provider,
    size = 13,
    class: className = '',
  }: {
    provider: string | null | undefined;
    size?: number;
    class?: string;
  } = $props();

  let providerID = $derived(asProviderID(provider));
  // Render mask-backed brand glyphs directly as one <span> instead of nesting
  // a second brand-icon component per sidebar row or picker entry.
  // claude-tui shares Claude's glyph in terminal green, marking the live-TUI
  // provider at a glance.
  let maskIcon = $derived.by(() => {
    if (providerID === 'codex') {
      return { maskClass: openaiMaskClass(), brandClass: 'lucide-openai' };
    }
    if (providerID === 'claude-tui') {
      return { maskClass: claudeMaskClass(), brandClass: 'lucide-claude text-provider-claude-tui' };
    }
    if (providerID === 'claude') {
      return { maskClass: claudeMaskClass(), brandClass: 'lucide-claude text-provider-claude' };
    }
    return null;
  });
</script>

{#if maskIcon}
  <span
    aria-hidden="true"
    class="mask-icon {maskIcon?.maskClass ?? ''} {maskIcon?.brandClass ?? ''} shrink-0 opacity-95 {className}"
    style={maskIconStyle(size)}
  ></span>
{:else if providerID === 'agy'}
  <img
    src={antigravityIconUrl}
    alt=""
    aria-hidden="true"
    width={size}
    height={size}
    draggable="false"
    class="lucide-antigravity inline-block shrink-0 select-none object-contain opacity-95 {className}"
    style="width:{size}px;height:{size}px"
  />
{:else}
  <span
    class="inline-flex items-center justify-center rounded-sm bg-surface-2 text-[0.625rem] font-semibold uppercase text-fg-muted {className}"
    style="width: {size}px; height: {size}px;"
    aria-hidden="true"
  >{(provider ?? '?').slice(0, 1)}</span>
{/if}
