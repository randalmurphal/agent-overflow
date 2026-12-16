<script lang="ts">
  import { untrack } from 'svelte';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import Icon from '../primitives/Icon.svelte';
  import type { Item } from '../../types/models';
  import { chatRowDomId } from '../../utils/chatDomIds';
  import type {
    PaneSession,
    RowUiRegistry,
    ScrollHost,
  } from '../../stores/threadPaneRoles';
  import { createPayloadExpansion } from '../../stores/payloadExpansion.svelte';
  import { useLeasedItemExpansion } from './useLeasedPayloadExpansion.svelte';
  import {
    SESSION_PAYLOAD_EXPANSION_STATE_KEY,
    payloadVersionForItem,
  } from '../../utils/payloadVersion';
  import { sessionDividerLabel } from '../../utils/sessionDivider';
  import { preservePaneScrollAnchor } from './preserveScrollAnchor';
  import { nestedScroll } from '../../utils/scroll/wheelAttribution';

  // The row a session switch writes in its boundary turn
  // (docs/specs/thread-sessions.md). Expanded, it shows the opening block
  // the next session's first message carried: the payload reads serve the
  // row's facts as that block, never the facts themselves.
  let { pane, item }: { pane?: PaneSession & RowUiRegistry & ScrollHost; item: Item } = $props();

  let detailDomId = $derived(chatRowDomId(pane, 'session-detail', item.id));
  const label = $derived(sessionDividerLabel(item));
  const hasOpening = $derived(item.payloadKind === 'session_facts' && Boolean(item.payloadId));

  // No-pane fallback (tests, detached renders). The row and its facts are
  // written once with the switch, so the settled payloadVersion is correct.
  const localFallback = untrack(() =>
    pane
      ? null
      : createPayloadExpansion(
          () => item.payloadId,
          () => item.threadId,
          {
            loadMode: 'full',
            payloadVersion: () => payloadVersionForItem(item),
          },
        ),
  );
  const expansionRef = useLeasedItemExpansion({
    enabled: () => hasOpening,
    getPane: () => pane,
    getItem: () => item,
    getFallback: () => localFallback,
    getOptions: () => ({
      loadMode: 'full',
      stateKey: SESSION_PAYLOAD_EXPANSION_STATE_KEY,
      // Module-scope helper only: the pane registry retains this callback
      // for the entry's lifetime (see RowExpansionStateOptions).
      payloadVersion: payloadVersionForItem,
    }),
  });
  const expansion = $derived(expansionRef.current);
  const expanded = $derived(expansion?.expanded ?? false);

  async function handleToggle(): Promise<void> {
    if (!expansion) return;
    if (expanded) expansion.collapse();
    else await expansion.expand();
  }
</script>

<div data-testid="session-divider" class="my-8">
  <div
    class="flex items-center gap-3 text-[0.625rem] uppercase tracking-[0.18em] text-fg-subtle"
  >
    <div class="timeline-hairline min-w-6 flex-1"></div>
    {#if hasOpening}
      <button
        type="button"
        data-testid="session-toggle"
        aria-expanded={expanded}
        aria-controls={detailDomId}
        aria-label="Toggle what the new session was told"
        class="flex cursor-pointer items-center gap-1.5 bg-transparent uppercase tracking-[0.18em] text-fg-subtle hover:text-fg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
        onclick={(event) => preservePaneScrollAnchor(pane, event, handleToggle)}
      >
        <span aria-hidden="true">
          <Icon icon={expanded ? ChevronDown : ChevronRight} size={11} strokeWidth={2} class="opacity-70" />
        </span>
        <span data-testid="session-label" class="text-balance text-center wrap-anywhere">{label}</span>
      </button>
    {:else}
      <span data-testid="session-label" class="text-balance text-center wrap-anywhere">{label}</span>
    {/if}
    <div class="timeline-hairline min-w-6 flex-1"></div>
  </div>

  {#if hasOpening && expanded && expansion}
    <div
      id={detailDomId}
      data-testid="session-detail"
      use:nestedScroll
      class="mx-auto mt-3 max-h-60 max-w-2xl overflow-y-auto rounded-[var(--radius-control)] border border-border-subtle bg-surface-2/20 px-4 py-3 text-xs leading-relaxed text-fg-muted"
    >
      {#if expansion.loading}
        <p class="text-fg-subtle" role="status" aria-live="polite">Loading…</p>
      {:else if expansion.error}
        <p class="text-error" role="alert">Failed to load what the new session was told: {expansion.error}</p>
        <button
          type="button"
          data-testid="session-retry"
          class="mt-2 cursor-pointer rounded text-accent hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
          onclick={() => expansion.retry()}
        >
          Retry
        </button>
      {:else}
        <div data-testid="session-opening" class="whitespace-pre-wrap">{expansion.displayData}</div>
      {/if}
    </div>
  {/if}
</div>
