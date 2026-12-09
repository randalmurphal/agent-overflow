<script lang="ts">
  // Compact agent LEAF row. Three shapes share it:
  //
  //   - The launch row of a DETACHED Claude launch (`launchRunsDetached`:
  //     the §E5 async ack, run_in_background, a SendMessage resume
  //     carrier, or backgrounded mid-flight). This is the pre-card
  //     background launch row: robot icon, label, model, description, the
  //     `backgrounded` indicator, the launch time. No ticker (the launch
  //     stays `running` forever) and no text pill (c58f9b55). Two approved
  //     changes, and no others: the open-in-pane door (user ruling
  //     2026-08-23), and the indicator in ToolHeaderMeta's status slot
  //     turning off once, when the launch settles, read from the row's own
  //     stored liveness bit (utils/chatRowState.ts, ruling 2026-09-25). Its box stays
  //     with the dots hidden, so nothing on the row moves.
  //     Everything the agent does shows on its card at the completion
  //     point (`SubagentGroupNode.anchor`); this row never reads the
  //     completion sibling.
  //   - The background tray's agent entry: the host supplies the
  //     completion as `statusItem`, its own duration and its actions.
  //   - The two page-boundary shapes: a depth-cap flattened launch and a
  //     completion sibling whose launch is outside the loaded window.
  //
  // The inline timeline renders awaited launches as the shared agent card
  // (SubagentGroup); this row is deliberately header-only. The old
  // expandable body that parsed the payload JSONL back into a
  // pseudo-transcript (ClaudeSubagentTranscript) is DELETED
  // (docs/specs/agent-visibility.md migration table, "ack-text
  // rendering"): the agent's transcript exists as real rows under the
  // launch, streamed live or delivered by the session mirror, and renders
  // in the card body and the agent pane. A stamped output-file `error`
  // state still surfaces here as an inline error line, because a silently
  // incomplete transcript reads exactly like a complete one.

  import type { Snippet } from 'svelte';
  import type { HostDisclosure } from './hostDisclosure';
  import PanelRightOpen from '@lucide/svelte/icons/panel-right-open';
  import type { Item } from '../../types/models';
  import { paneWorkspacePath } from '../../stores/thread.svelte';
  import type {
    PaneSession,
    RowUiRegistry,
    PaneDoors,
    TimelineSource,
    ScrollHost,
  } from '../../stores/threadPaneRoles';
  import Icon from '../primitives/Icon.svelte';
  import ToolDecisionChip from './ToolDecisionChip.svelte';
  import ToolKindIcon from './ToolKindIcon.svelte';
  import { parseJsonObject } from '../../utils/parseJsonObject';
  import { presentToolCardInputPreview } from './toolCardPreview';
  import TranscriptDisclosureHeader from './TranscriptDisclosureHeader.svelte';
  import { formatDurationMs, formatTimeOfDay } from '../../utils/format';
  import {
    deriveClaudeSubagentDescription,
    deriveClaudeSubagentEffort,
    deriveClaudeSubagentEffortAlternatives,
    deriveClaudeSubagentLabel,
    deriveClaudeSubagentModel,
    readClaudeSubagentInput,
  } from '../../utils/claudeSubagentLabel';
  import {
    claudeThreadSubagentEffortLabel,
    subagentEffortLabel,
  } from '../../stores/subagentEffort';
  import { joinLabelParts } from '../../utils/effortLabels';
  import {
    agentScopeRootId,
    claudeResumeCarrierIdentity,
    isClaudeResumeCarrierItem,
  } from '../../utils/subagentLaunch';
  import { displayModelLabel } from '../../utils/modelLabels';
  import ToolHeaderMeta from './ToolHeaderMeta.svelte';
  import ToolRowStatusIndicator from './ToolRowStatusIndicator.svelte';
  import RowError from './RowError.svelte';
  import {
    agentEndedRowError,
    indicatorStateForItem,
    rowErrorWithFallback,
    type IndicatorState,
  } from '../../utils/chatRowState';
  import { createRunningElapsed } from './useRunningElapsed.svelte';

  let {
    pane,
    item,
    displayItem,
    statusItem,
    durationLabel = '',
    showTimestamp = true,
    hostActions,
    agentLayout = false,
    headerMetrics,
    headerDetails,
    disclosure,
    onActivate,
    indicatorOverride,
    showOpenPane = true,
  }: {
    pane?: PaneDoors & PaneSession & RowUiRegistry & ScrollHost & TimelineSource;
    item: Item;
    displayItem?: Item;
    statusItem?: Item;
    durationLabel?: string;
    showTimestamp?: boolean;
    /** A host's own row actions (the tray's stop/open). Replaces the open-pane door. */
    hostActions?: Snippet;
    agentLayout?: boolean;
    headerMetrics?: Snippet;
    headerDetails?: Snippet;
    /** A host-owned body under this header (the tray's digest). Without one the row is header-only. */
    disclosure?: HostDisclosure;
    /** Header click when the row has nothing to expand. */
    onActivate?: () => void;
    /**
     * The indicator a host that knows more than the rows do sets: the tray
     * shows a parked agent (served run state) whose launch row still says
     * `running`. Undefined keeps the status-derived indicator.
     */
    indicatorOverride?: IndicatorState;
    /** Whether the default open-in-pane affordance may render when hostActions is omitted. */
    showOpenPane?: boolean;
  } = $props();
  let expandable = $derived(disclosure?.expandable === true);

  // The launch this row stands for. A completion sibling names it through
  // `completionOf`; every other shape IS the launch.
  let launchId = $derived(item.kind === 'tool_completion' ? (item.completionOf ?? '') : item.id);
  // A completion leaf (page boundary: its launch outside the loaded
  // window, or a depth-cap flatten) renders with its LAUNCH's identity
  // when the launch is loaded. The completion item stays the status source.
  let launchItem = $derived(
    item.kind === 'tool_completion' && launchId ? pane?.getItemById(launchId) : undefined,
  );
  let effectiveDisplayItem = $derived(displayItem ?? launchItem ?? item);
  let effectiveStatusItem = $derived(statusItem ?? item);
  let summaryMeta = $derived(parseJsonObject(effectiveDisplayItem.payloadMeta));
  let displayMeta = $derived(parseJsonObject(effectiveDisplayItem.meta));
  let itemMeta = $derived(parseJsonObject(item.meta));
  let statusPayloadMeta = $derived(parseJsonObject(effectiveStatusItem.payloadMeta));
  let agentToolName = $derived(effectiveDisplayItem.toolName === 'Task' ? 'Agent' : (effectiveDisplayItem.toolName ?? 'Agent'));
  let agentInputObject = $derived(readClaudeSubagentInput(summaryMeta, displayMeta));
  // A §E6 resume carrier's identity (type / model / description) lives in
  // its stamped meta, not its SendMessage input — the input only names
  // the recipient agent id, which is noise to a reader.
  let carrierIdentity = $derived(
    isClaudeResumeCarrierItem(effectiveDisplayItem)
      ? claudeResumeCarrierIdentity(effectiveDisplayItem)
      : null,
  );
  let agentLabel = $derived(
    carrierIdentity?.name ?? deriveClaudeSubagentLabel(agentInputObject, agentToolName),
  );
  let model = $derived(
    carrierIdentity
      ? carrierIdentity.model
      : deriveClaudeSubagentModel(agentInputObject, displayMeta, agentToolName),
  );
  let effort = $derived(
    carrierIdentity
      ? carrierIdentity.effort
      : deriveClaudeSubagentEffort(agentInputObject, displayMeta, agentToolName),
  );
  let effortAlternatives = $derived(
    carrierIdentity
      ? carrierIdentity.effortAlternatives
      : deriveClaudeSubagentEffortAlternatives(agentInputObject, displayMeta, agentToolName),
  );
  let effectiveProvider = $derived<'claude' | 'agy'>(
    pane?.thread?.provider === 'agy' || displayMeta?.provider === 'agy' ? 'agy' : 'claude',
  );
  // "Opus 4.7 · xHigh": the model and the effort it runs at, in one affix.
  let modelLabel = $derived(joinLabelParts(
    model ? displayModelLabel(effectiveProvider, model) : '',
    effectiveProvider === 'claude'
      ? claudeThreadSubagentEffortLabel(effectiveDisplayItem.threadId, pane?.thread?.projectId, model, effort, effortAlternatives)
      : subagentEffortLabel('agy', effort, undefined),
  ));
  let description = $derived(
    carrierIdentity ? carrierIdentity.description : deriveClaudeSubagentDescription(agentInputObject),
  );
  let inputPreview = $derived(
    description ||
      presentToolCardInputPreview(effectiveDisplayItem, summaryMeta, displayMeta, paneWorkspacePath(pane)).text,
  );
  let previewTitle = $derived([agentLabel, modelLabel, inputPreview].filter(Boolean).join(' · '));
  let time = $derived(formatTimeOfDay(effectiveStatusItem.createdAt));

  // A backgrounded launch never leaves `running`, so it gets no elapsed
  // ticker; its indicator is the `backgrounded` dots until it settles.
  let isBackgroundedLaunch = $derived(
    effectiveStatusItem.kind === 'tool_call' && effectiveStatusItem.isBackground === true,
  );
  let isRunning = $derived(effectiveStatusItem.status === 'running' || effectiveStatusItem.status === 'streaming');
  const ticker = createRunningElapsed(
    () => isRunning && durationLabel === '' && !isBackgroundedLaunch,
    () => item.createdAt,
  );
  let durationMs = $derived.by<number | null>(() => {
    const d = summaryMeta?.durationMs;
    return typeof d === 'number' && d >= 0 ? d : null;
  });
  let durationMeta = $derived({
    testId: 'agent-row-duration',
    label: durationLabel || (durationMs !== null ? formatDurationMs(durationMs) : ticker.label),
  });
  let timestampMeta = $derived(
    showTimestamp ? { testId: 'agent-row-time', value: effectiveStatusItem.createdAt, label: time } : undefined,
  );
  // The output-file state triage stamped on this row.
  // Only the ERROR is rendered — 'loading' and 'loaded' describe payload
  // availability the card and pane own now.
  let deferredOutputError = $derived.by(() => {
    const state = itemMeta?.notification_output_state ?? itemMeta?.output_file_state;
    if (state !== 'error') return '';
    const error = itemMeta?.notification_output_error ?? itemMeta?.output_file_error;
    return typeof error === 'string' && error ? error : 'Task output could not be read.';
  });
  let indicatorState = $derived(
    indicatorOverride ?? indicatorStateForItem(effectiveStatusItem, { payloadMeta: statusPayloadMeta }),
  );
  // A completion something other than the agent wrote (its session's
  // death, a wake Claude dropped) is neither a failure nor a user's stop;
  // its own line says what happened.
  let statusItemMeta = $derived(parseJsonObject(effectiveStatusItem.meta));
  let rowError = $derived(
    agentEndedRowError(effectiveStatusItem.status, statusItemMeta)
      ?? rowErrorWithFallback(effectiveStatusItem, { meta: statusPayloadMeta, fallback: 'Agent failed', stopped: 'Agent stopped' }),
  );

  // Same door the card uses: the PANE decides where opening routes (the
  // base pane opens its agent companion; the scoped facade pushes a
  // breadcrumb hop). A host that supplies its own actions (the background
  // tray) keeps them; the default is the open affordance, so the launch
  // row is the way into a running background agent's transcript.
  let opensAgentPane = $derived(showOpenPane && pane !== undefined && hostActions === undefined && launchId !== '');
  // The scope is the TRANSCRIPT ROOT, which is this launch except on a
  // §E6 resume carrier: Claude parents every resumed round's rows to the
  // ORIGINAL launch, so scoping to the carrier would open an empty pane.
  // The label stays this row's, which is the agent the reader clicked.
  let paneScopeId = $derived.by(() => {
    const launchRow = item.kind === 'tool_completion' ? launchItem : item;
    return launchRow ? agentScopeRootId(launchRow) : launchId;
  });
  function openInPane(event: MouseEvent): void {
    event.stopPropagation();
    pane?.openAgentPane(paneScopeId, agentLabel);
  }
</script>

{#snippet rowActions()}
  {#if hostActions}
    {@render hostActions()}
  {:else if opensAgentPane}
    <button
      type="button"
      onclick={openInPane}
      title="Open in agent pane"
      aria-label="Open {agentLabel} in agent pane"
      data-testid="agent-row-open-pane"
      class="ao-hover-reveal inline-flex items-center justify-center opacity-0 focus-visible:opacity-100 compact:opacity-100 rounded p-0.5 text-text-secondary hover:text-text-primary cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
    >
      <Icon icon={PanelRightOpen} size={12} />
    </button>
  {/if}
{/snippet}

<div class="ao-tool-row overflow-hidden" data-testid="agent-row" data-tool-kind="robot">
  <TranscriptDisclosureHeader
    {agentLayout}
    metrics={headerMetrics}
    details={headerDetails}
    onActivate={expandable ? undefined : onActivate}
    expanded={disclosure?.expanded === true}
    {expandable}
    controls={expandable ? disclosure?.controls : undefined}
    onToggle={disclosure ? () => disclosure.onToggle() : undefined}
    testId="agent-row-toggle"
    class="rounded-[var(--radius-control)] px-1 py-1 {expandable ? 'hover:bg-surface-2/20' : ''}"
  >
    {#snippet icon()}<ToolKindIcon kind="robot" ariaLabel="agent" />{/snippet}
    {#snippet label()}<span data-testid="agent-row-label">agent</span>{/snippet}
    {#snippet body()}
      <span class="min-w-0 flex-1 truncate text-[0.75rem] text-fg-muted/75" data-testid="agent-row-preview" title={previewTitle}>
        <span class="text-fg-muted">{agentLabel}</span>{#if modelLabel}<span class="ml-1 text-fg-hint">({modelLabel})</span>{/if}{#if inputPreview}<span class="ml-2">{inputPreview}</span>{/if}
      </span>
    {/snippet}
    {#snippet actions()}
      <ToolDecisionChip decision={item.decision} />
      <ToolHeaderMeta
        statusSlotTestId="agent-row-status-slot"
        duration={durationMeta}
        timestamp={timestampMeta}
        actions={hostActions || opensAgentPane ? rowActions : undefined}
      >
        {#snippet status()}
          <ToolRowStatusIndicator item={effectiveStatusItem} state={indicatorState} testId="agent-row-status" />
        {/snippet}
      </ToolHeaderMeta>
    {/snippet}
  </TranscriptDisclosureHeader>

  {#if rowError}
    <div class="ml-[5.25rem] compact:ml-5 px-3 pb-1" data-testid="agent-row-error">
      <RowError tone={rowError.tone} msg={rowError.msg} />
    </div>
  {/if}
  {#if deferredOutputError}
    <div class="ml-[5.25rem] compact:ml-5 px-3 pb-1" data-testid="agent-row-output-error">
      <RowError tone="error" msg={deferredOutputError} />
    </div>
  {/if}
</div>
