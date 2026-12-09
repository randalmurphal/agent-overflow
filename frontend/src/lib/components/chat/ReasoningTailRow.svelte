<script lang="ts">
  // Shared disclosure row for the two reasoning-tail kinds — thinking and
  // compaction_reasoning. Both stream model reasoning, clamp it to a sliding
  // 3-line tail while collapsed (via TailClampedText + reasoningBodyText), and
  // reveal the full payload on expand. They differ only in icon/label, their
  // id/testid prefix, and their payload-expansion namespace, all passed in as
  // props. Keeping the expansion wiring + disclosure chrome here means a
  // row-contract change lands once instead of drifting between two near-identical
  // components. ThinkingBlock and CompactionReasoning are the thin wrappers that
  // configure it; TimelineLeaf renders those by kind.
  import { untrack } from 'svelte';
  import type { Item } from '../../types/models';
  import { chatRowDomId } from '../../utils/chatDomIds';
  import type {
    PaneSession,
    RevealRead,
    RowUiRegistry,
    ScrollHost,
  } from '../../stores/threadPaneRoles';
  import {
    createPayloadExpansion,
    keepExpandedPayloadFresh,
  } from '../../stores/payloadExpansion.svelte';
  import Scissors from '@lucide/svelte/icons/scissors';
  import Icon from '../primitives/Icon.svelte';
  import TranscriptDisclosureHeader from './TranscriptDisclosureHeader.svelte';
  import ToolKindIcon from './ToolKindIcon.svelte';
  // The component above is the SVG dispatcher; this is its `kind` union. Aliased
  // because the value import and the type share the name `ToolKindIcon`.
  import type { ToolKindIcon as ToolKindName } from './toolCardHeader';
  import { preservePaneScrollAnchor } from './preserveScrollAnchor';
  import {
    thinkingPayloadCacheEnabled,
    thinkingPayloadVersionForItem,
  } from '../../utils/payloadVersion';
  import { formatTimeOfDay } from '../../utils/format';
  import { useLeasedItemExpansion } from './useLeasedPayloadExpansion.svelte';
  import TailClampedText from './TailClampedText.svelte';
  import { reasoningBodyText } from './reasoningTailSource';

  let {
    pane,
    item,
    stateKey,
    iconKind,
    iconAriaLabel,
    labelText,
    idPrefix,
    toggleAriaLabel,
    discarded = false,
  }: {
    pane?: PaneSession & RevealRead & RowUiRegistry & ScrollHost;
    item: Item;
    // The row was discarded by the provider after a stalled response and is
    // kept as a muted record (utils/discardedItems.ts). Presentation only:
    // the row's content, expansion and reveal behave as for any settled row.
    discarded?: boolean;
    // Payload-expansion namespace for this row kind — keeps a thinking row, a
    // compaction reasoning row, and a sibling compaction divider from colliding
    // on the same item id.
    stateKey: string;
    iconKind: ToolKindName;
    iconAriaLabel: string;
    labelText: string;
    // Stable prefix for the controls id, the disclosure/body testids, and the
    // TailClampedText body id (e.g. 'thinking' → thinking-toggle / thinking-body).
    idPrefix: string;
    toggleAriaLabel: string;
  } = $props();

  const localFallback = untrack(() =>
    pane
      ? null
      : createPayloadExpansion(
          () => item.payloadId,
          () => item.threadId,
          {
            payloadVersion: () => thinkingPayloadVersionForItem(item),
            loadMode: 'full',
            cacheEnabled: () => item.status !== 'streaming',
          },
        ),
  );
  const expansionRef = useLeasedItemExpansion({
    getPane: () => pane,
    getItem: () => item,
    getFallback: () => localFallback,
    getOptions: () => ({
      loadMode: 'full',
      stateKey,
      // Module-scope helpers only: the pane registry retains these callbacks for
      // the entry's lifetime (see RowExpansionStateOptions). They are item-keyed
      // and kind-agnostic, so both reasoning kinds share them on purpose.
      payloadVersion: thinkingPayloadVersionForItem,
      cacheEnabled: thinkingPayloadCacheEnabled,
    }),
  });
  // One derived id for both halves of the disclosure (utils/chatDomIds.ts):
  // the header's `controls` and the body's `id` must be one string.
  let bodyDomId = $derived(chatRowDomId(pane, idPrefix, item.id));
  const expansion = $derived(expansionRef.current!);
  keepExpandedPayloadFresh(
    () => expansion,
    () => Boolean(item.payloadId),
  );

  // A settled row's reveal can still be draining; the expanded body follows
  // it until it catches up (reasoningBodyText).
  const isStreaming = $derived(item.status === 'streaming' || (pane?.isItemSmoothing(item.id) ?? false));

  // Single source of truth: the expansion handle. No "default expanded while
  // streaming" — the row sits in the tail-clamped state through streaming,
  // settle, and reload until the user opts in.
  const expanded = $derived(expansion.expanded);

  // Body text source. The per-pane live smoother window grows only at its
  // end and drops text only at line starts, which TailClampedText requires:
  // its 3-line clip scrolls older lines off the top, and its wrap-stable
  // layout window assumes append-only growth. `item.summary` is trimmed to
  // THINKING_TAIL_RUNES for memory; reading it directly reintroduces the
  // "5 words appear at once past 400 runes" symptom. The live tail survives
  // a content-consistent settle (retained until the offscreen row-UI prune
  // reclaims it) so the clamp's visible lines never re-wrap in front of the
  // reader at the settle boundary; overwrite settles, removal, and remounts
  // fall back to the trimmed summary / loaded payload. See
  // reasoningTailSource for the selection.
  const bodyText = $derived(
    reasoningBodyText({
      summary: item.summary ?? '',
      liveWindow: pane?.liveThinkingWindowForItem(item.id) ?? null,
      liveText: () => pane?.liveThinkingTailForItem(item.id) ?? null,
      persisted: expansion.displayData ?? '',
      expanded,
      isStreaming,
    }),
  );

  async function handleToggle() {
    if (expanded) {
      expansion.collapse();
    } else {
      await expansion.expand();
    }
  }

  const time = $derived(formatTimeOfDay(item.createdAt));
  const isoTime = $derived(new Date(item.createdAt).toISOString());
  const DISCARDED_LABEL = 'Discarded by Claude after the response stalled';
</script>

<TranscriptDisclosureHeader
  {expanded}
  controls={bodyDomId}
  ariaLabel={discarded ? `${toggleAriaLabel}, discarded by Claude after the response stalled` : toggleAriaLabel}
  testId={`${idPrefix}-toggle`}
  class="!items-start rounded-[var(--radius-control)] px-1 py-1 hover:bg-surface-2/20 {discarded ? 'discarded-reasoning' : ''}"
  headerTestId={`${idPrefix}-header`}
  buttonClass="!items-start"
  onToggle={(event) => preservePaneScrollAnchor(pane, event, handleToggle)}
>
  {#snippet icon()}
    {#if discarded}
      <!-- The discard cue takes the kind icon's place, in the same box: a
           visible tag would take its width from the text beside it and
           rewrap it the moment the mark lands, and the dim alone can be
           nothing where the theme's reasoning text is already at the
           contrast floor. The scissors match the record row's. The
           button's own label names the discard (it overrides any label
           inside it), so the cue is hidden from assistive tech. -->
      <span
        class="flex size-3.5 items-center justify-center text-fg-subtle"
        aria-hidden="true"
        title={DISCARDED_LABEL}
        data-testid={`${idPrefix}-discarded`}
      ><Icon icon={Scissors} size={14} strokeWidth={2} /></span>
    {:else}
      <ToolKindIcon kind={iconKind} ariaLabel={iconAriaLabel} />
    {/if}
  {/snippet}
  {#snippet label()}<span data-testid={`${idPrefix}-label`}>{labelText}</span>{/snippet}
  {#snippet body()}
    <!-- Expanded, the body is the row's find text; collapsed, it shows
         a tail whose lines depend on the pane's width. -->
    <TailClampedText
      text={bodyText.text}
      textStart={bodyText.start}
      {expanded}
      findText={expanded}
      id={bodyDomId}
      testId={`${idPrefix}-body`}
    />
  {/snippet}
  {#snippet actions()}
    <time class="shrink-0 pt-[2px] text-[0.625rem] tabular-nums text-fg-hint" datetime={isoTime}>{time}</time>
  {/snippet}
</TranscriptDisclosureHeader>
