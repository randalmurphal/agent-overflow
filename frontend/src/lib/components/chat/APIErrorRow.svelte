<script lang="ts">
  /*
   * Retry-exhausted assistant API error row. Rendered for items whose
   * `kind === 'api_error'`, which come from `EventError` envelopes tagged with
   * a normalized `api_error_enum` (or legacy `meta.error`: rate_limit,
   * authentication_failed, billing_error, invalid_request, server_error,
   * max_output_tokens, unknown). Provider-specific copy and links come from
   * `providers/catalog.ts` so non-Claude providers never inherit Anthropic
   * billing links or hints.
   */
  import AlertCircle from '@lucide/svelte/icons/alert-circle';
  import Icon from '../primitives/Icon.svelte';
  import type { Item } from '../../types/models';
  import {
    getProviderDefinition,
    type ProviderAPIErrorAction,
    type ProviderAPIErrorCopy,
  } from '../../providers/catalog';
  import { parseJsonObject } from '../../utils/parseJsonObject';

  let { item, provider = null }: { item: Item; provider?: string | null } = $props();

  const meta = $derived(parseJsonObject(item.meta));
  const errorEnum = $derived.by(() => {
    if (typeof meta?.api_error_enum === 'string' && meta.api_error_enum.trim() !== '') {
      return meta.api_error_enum.trim();
    }
    return typeof meta?.error === 'string' ? meta.error.trim() : '';
  });

  type ErrorPresentation = { action?: ProviderAPIErrorAction; hint?: string };

  const DEFAULT_API_ERRORS: ProviderAPIErrorCopy = {
    serverErrorHint: 'API server error — try again in a moment.',
    authenticationHint: 'Reauthenticate to continue.',
  };

  const providerCopy = $derived(getProviderDefinition(provider)?.apiErrors ?? DEFAULT_API_ERRORS);

  const presentation = $derived.by<ErrorPresentation>(() => {
    switch (errorEnum) {
      case 'rate_limit':
        return { action: providerCopy.billingAction, hint: providerCopy.rateLimitHint };
      case 'billing_error':
        return { action: providerCopy.billingAction };
      case 'authentication_failed':
        return { hint: providerCopy.authenticationHint };
      case 'server_error':
        return { hint: providerCopy.serverErrorHint };
      case 'max_output_tokens':
        return {
          hint: 'The model hit its max-output-tokens cap. Re-prompt or split the request.',
        };
      default:
        return {};
    }
  });
</script>

<div
  class="mb-3 rounded-[var(--radius-control)] border border-error/30 bg-error/10 px-3 py-2 text-sm text-error"
  data-testid="api-error-row"
  data-error-enum={errorEnum}
  role="alert"
>
  <div class="flex items-start gap-2">
    <Icon icon={AlertCircle} size={14} strokeWidth={2} class="mt-0.5 shrink-0 opacity-90" />
    <div class="flex-1 space-y-1">
      <div>{item.summary || 'API error'}</div>
      {#if presentation.hint}
        <div class="text-[0.75rem] text-error/80">{presentation.hint}</div>
      {/if}
      {#if presentation.action}
        <div>
          <a
            href={presentation.action.href}
            class="text-[0.75rem] underline hover:no-underline"
            target="_blank"
            rel="noopener noreferrer"
          >
            {presentation.action.label}
          </a>
        </div>
      {/if}
    </div>
  </div>
</div>
