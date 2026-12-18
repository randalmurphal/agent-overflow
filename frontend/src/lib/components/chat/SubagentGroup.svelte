<script lang="ts">
  // Each card shows the execution at its anchor. Its digest has its own
  // window. In an agent pane the header navigates to the next scope.
  import { chatRowDomId } from '../../utils/chatDomIds';
  import ToolKindIcon from './ToolKindIcon.svelte';
  import ToolHeaderMeta from './ToolHeaderMeta.svelte';
  import { deriveCompletionStatus } from '../../utils/toolCompletionStatus';
  import { parseJsonObject } from '../../utils/parseJsonObject';
  import { formatDurationMs, formatElapsedSeconds, formatTokens } from '../../utils/format';
  import { createSharedNowClock } from './useRunningElapsed.svelte';
  import {
    deriveClaudeSubagentDescription,
    deriveClaudeSubagentEffort,
    deriveClaudeSubagentEffortAlternatives,
    deriveClaudeSubagentModel,
    readClaudeSubagentInput,
  } from '../../utils/claudeSubagentLabel';
  import {
    claudeThreadSubagentEffortLabel,
    subagentEffortLabel,
  } from '../../stores/subagentEffort';
  import { joinLabelParts } from '../../utils/effortLabels';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import {
    decoratedSubagentAggregates,
    type SubagentGroupNode,
  } from '../../utils/subagentGrouping';
  import {
    agentScopeRootId,
    claudeResumeCarrierIdentity,
    completionAnswerPreview,
    codexSubagentLaunchInfo,
    codexSubagentTaskDescription,
    isClaudeResumeCarrierItem,
    isCodexAgentLaunchItem,
    launchRunsDetached,
    subagentLaunchInfo,
    subagentProvider,
    type SubagentLaunchContext,
  } from '../../utils/subagentLaunch';
  import { providerHasFeature } from '../../providers/catalog';
  import { parkedStopFromItem, parkedStopSentence } from '../../utils/parkedStop';
  import { liveSubagentProgress } from '../../stores/subagentProgress.svelte';
  import {
    formatToolUses,
    resolveSubagentProgress,
  } from '../../utils/subagentProgress';
  import { threadScopeGrant } from '../../transport/entityScopes';
  import TranscriptDisclosureHeader from './TranscriptDisclosureHeader.svelte';
  import ToolRowStatusIndicator from './ToolRowStatusIndicator.svelte';
  import RowError from './RowError.svelte';
  import { indicatorStateForItem } from '../../utils/chatRowState';
  import { subagentCardOutputError, subagentCardRowError, subagentCardSpan } from './subagentCardStatus';
  import { preservePaneScrollAnchor } from './preserveScrollAnchor';
  import SubagentCardActions from './SubagentCardActions.svelte';
  import AgentDigestTimeline from './AgentDigestTimeline.svelte';
  import SubagentParkedReport from './SubagentParkedReport.svelte';
  import { displayModelLabel } from '../../utils/modelLabels';

  let { pane, group }: { pane: ThreadPane; group: SubagentGroupNode } = $props();
  const navigationOnly = $derived(Boolean(pane.agentScopeRootId));
  const expanded = $derived(!navigationOnly && pane.isSubagentGroupExpanded(group.groupKey));

  function toggle(): void {
    if (!navigationOnly) pane.toggleSubagentGroupExpanded(group.groupKey);
  }

  // Resolve at the row boundary, exactly like `TimelineLeaf`: the node
  // tree is a STRUCTURAL snapshot rebuilt per `timelineRevision`, so
  // everything on this card that moves inside a turn (parent status,
  // descendant count, the latest-action preview) is read from the store here
  // rather than patched into the node upstream. Doing it upstream made
  // every streaming tick of every group descendant rebuild the whole
  // projection (grouping, run wrapping and the virtualizer's data array).
  // A backgrounded launch row stays `running` forever by design (the tray
  // invariant: the launch is immutable and the outcome arrives on a separate
  // `complete:<id>` sibling). The grouping folds that sibling onto the node,
  // and it, not the launch, is what says whether this agent finished, how
  // it finished, and when. An awaited launch has no sibling and completes in
  // place, so the launch row remains the source there.
  let completionItem = $derived(
    group.completion
      ? (pane.getItemById(group.completion.id) ?? group.completion)
      : null,
  );
  let parent = $derived(pane.getItemById(group.parent.id)
    ?? completionItem?.completionLaunch
    ?? group.parent);
  let statusItem = $derived(completionItem ?? parent);
  // The report line, read off the stop this card sits at (Codex
  // FINAL_ANSWER, Claude output-file report, a parked stop's report head).
  let completionAnswer = $derived(
    completionAnswerPreview(parent, completionItem, pane.thread?.provider),
  );
  let parkedStop = $derived(parkedStopFromItem(completionItem));
  // The main timeline holds no child rows, so a collapsed card's count and
  // preview come from the backend decoration on the live anchor, which
  // triage re-pushes as the children are written.
  let decorated = $derived(decoratedSubagentAggregates(parent, completionItem));
  // Max, not replace: the same reconciliation `subagentGroupNode` does,
  // re-run against the live anchor. The node's count covers the children a
  // scoped window loads and whatever decoration existed when it was built;
  // only the decoration can move without a structural bump. Taking the max
  // picks up a decoration that lands mid-turn and falls back to the
  // structural count (never to zero) if a later upsert arrives without one.
  let descendantCount = $derived(Math.max(group.descendantCount, decorated.count));
  // The backend ranks a card's children; the node's build-time preview
  // stands in only for a write that carries no decoration at all.
  let latestChildSummary = $derived(decorated.present ? decorated.summary : group.latestChildSummary);
  // One derived id for both halves of the disclosure (utils/chatDomIds.ts):
  // the header's `controls` and the body's `id` must be one string.
  let groupDomId = $derived(chatRowDomId(pane, 'subagent-group', group.anchor.id));
  let parentMeta = $derived(parseJsonObject(parent.meta));
  let payloadMeta = $derived(parseJsonObject(parent.payloadMeta));
  let statusPayloadMeta = $derived(
    completionItem ? parseJsonObject(completionItem.payloadMeta) : payloadMeta,
  );
  let inputObject = $derived(readClaudeSubagentInput(payloadMeta, parentMeta));
  let parentToolName = $derived((parent.toolName ?? '').trim());

  // The provider-neutral launch identity: kind chip, display name,
  // async-ness. The context answers "does this launch have children?"
  // from the node (built from the rows the window holds) and the live
  // anchor's decoration. A group node whose row somehow stops answering
  // the predicate (cannot happen for the kinds the grouping mints, but the
  // type allows it) falls back to a plain foreground agent presentation
  // rather than a blank header.
  let launchCtx = $derived<SubagentLaunchContext>({
    hasChildren: () => group.children.length > 0 || descendantCount > 0,
    threadProvider: pane.thread?.provider,
  });
  let identityItem = $derived(parent.toolName === 'collab_agent' && completionItem
    ? { ...parent, meta: completionItem.meta } : parent);
  let launchInfo = $derived(subagentLaunchInfo(identityItem, launchCtx));
  let effectiveProvider = $derived(subagentProvider(pane.thread?.provider, launchInfo));
  let kindLabel = $derived(launchInfo?.kind ?? 'agent');
  let agentTitle = $derived(launchInfo?.name ?? (parentToolName || 'Agent'));
  // The model and the effort it runs at ("Opus 4.7 · xHigh"). Codex reports
  // the child's own; a Claude or Antigravity launch names them, or inherits
  // the session's.
  let modelLabel = $derived.by(() => {
    if (effectiveProvider === 'codex') {
      if (!launchInfo?.model) return '';
      return joinLabelParts(
        displayModelLabel('codex', launchInfo.model),
        subagentEffortLabel('codex', launchInfo.reasoningEffort ?? '', undefined),
      );
    }
    const model = launchInfo?.model
      || deriveClaudeSubagentModel(inputObject, parentMeta, parentToolName)
      || pane.effectiveModel || pane.thread?.model || '';
    if (!model) return '';
    const carrier = isClaudeResumeCarrierItem(parent) ? claudeResumeCarrierIdentity(parent) : null;
    const effort = carrier
      ? carrier.effort
      : deriveClaudeSubagentEffort(inputObject, parentMeta, parentToolName);
    if (effectiveProvider === 'agy') {
      return joinLabelParts(
        displayModelLabel('agy', model),
        subagentEffortLabel('agy', effort, undefined),
      );
    }
    const alternatives = carrier
      ? carrier.effortAlternatives
      : deriveClaudeSubagentEffortAlternatives(inputObject, parentMeta, parentToolName);
    return joinLabelParts(
      displayModelLabel('claude', model),
      claudeThreadSubagentEffortLabel(parent.threadId, pane.thread?.projectId, model, effort, alternatives),
    );
  });
  // The one-line task beside the title. Codex spawns read their OWN
  // shape (V1's plaintext prompt; V2 adds nothing, because its prompt is
  // encrypted and the label already brackets the task name);
  // a resume carrier reads the ORIGINAL agent's description off its
  // stamped meta (its SendMessage input only names the recipient id);
  // everything else reads the Claude input block.
  let inputDescription = $derived(
    isCodexAgentLaunchItem(parent)
      ? codexSubagentTaskDescription(codexSubagentLaunchInfo(parent))
      : isClaudeResumeCarrierItem(parent)
        ? claudeResumeCarrierIdentity(parent).description
        : deriveClaudeSubagentDescription(inputObject),
  );

  // ---- Status visualization (matches GenericToolCallRow) -----------

  let isRunning = $derived(
    statusItem.status === 'running' || statusItem.status === 'streaming',
  );

  // ---- Live progress (spec Q1) --------------------------------------
  // The live tick while the agent runs; the persisted final numbers once
  // it settled. `isRunning` (completion-aware) is passed as the liveness
  // override because the launch row of a background agent never leaves
  // `running`; see resolveSubagentProgress.
  let liveTick = $derived(isRunning ? liveSubagentProgress(parent.threadId, parent.id) : undefined);
  let progress = $derived(resolveSubagentProgress(parent, completionItem, liveTick, isRunning));
  let toolCountLabel = $derived(formatToolUses(progress.toolUses));
  let tokensLabel = $derived(
    progress.totalTokens !== null ? `${formatTokens(progress.totalTokens)} tokens` : '',
  );

  // "background" pill: the node runs detached from the main turn, stamped
  // at launch (§E5 async, run_in_background, Codex spawn) or mid-flight
  // (the background button / Ctrl+B, which lands as
  // `meta.subagentBackgroundedAt`).
  let isBackgroundNode = $derived(launchRunsDetached(launchInfo, parentMeta));

  // Background button (spec Q9): Claude foreground Agent/Task only, while
  // it runs. The CLI refuses to background a fork, a resume carrier is already
  // background, and Codex children are always async. BackgroundClaudeTask
  // rides `threads:operate`; a session without it gets no button.
  let canBackground = $derived(
    providerHasFeature(effectiveProvider, 'taskBackgrounding')
      && isRunning
      && !isBackgroundNode
      && threadScopeGrant('threads:operate', parent.threadId) === 'granted'
      && (parentToolName === 'Agent' || parentToolName === 'Task'),
  );
  let backgroundError = $state('');

  let previewText = $derived.by<string>(() => {
    // The live activity line is the freshest statement of what the agent
    // is doing right now (`task_progress.description`); the decorated
    // child summary and the Initializing placeholder are the fallbacks.
    if (isRunning && progress.activity) return progress.activity;
    // A finished agent's answer is its collapsed line (Codex FINAL_ANSWER,
    // Claude output-file report); the last progress message is not what a
    // reader wants from a finished agent.
    if (completionAnswer) return completionAnswer;
    if (latestChildSummary) return latestChildSummary;
    const activityConfirmed =
      descendantCount > 0 || inputObject?.run_in_background === false;
    return activityConfirmed && isRunning ? 'Initializing...' : '';
  });

  // Shared 1Hz clock (useRunningElapsed.svelte.ts) instead of a private
  // per-row interval: N running subagent cards tick one interval and one
  // state write per second, not N cascades. The completed branch keeps
  // its local parent.updatedAt math, which the shared label helper does
  // not model.
  const clock = createSharedNowClock(() => isRunning);

  let completionStatus = $derived(
    deriveCompletionStatus(statusItem, { meta: statusPayloadMeta }),
  );
  let indicatorState = $derived(
    indicatorStateForItem(statusItem, { payloadMeta: statusPayloadMeta }),
  );
  let statusMeta = $derived(
    completionItem ? parseJsonObject(completionItem.meta) : parentMeta,
  );

  let elapsedLabel = $derived.by<string>(() => {
    const { start, end } = subagentCardSpan({
      parent, statusItem, completionMeta: completionItem ? statusMeta : null,
      running: isRunning, now: isRunning ? clock.now : 0,
    });
    if (Number.isFinite(start) && start > 0 && Number.isFinite(end) && end > start) {
      return formatElapsedSeconds(Math.floor((end - start) / 1_000));
    }
    // A settled row with unusable timestamps (an imported session) still
    // has the provider's own wall-clock report in the persisted progress.
    return progress.durationMs !== null ? formatDurationMs(progress.durationMs) : '';
  });

  let durationMeta = $derived({ testId: 'subagent-group-duration', label: elapsedLabel });

  let rowError = $derived(subagentCardRowError(statusItem, completionStatus, statusMeta));
  let outputBackfillError = $derived(subagentCardOutputError(statusMeta));

  // Failed runs end in unfinished prose. A forked Skill already has its
  // own top-level answer and a parked card shows its report above the digest.
  let parkedReportId = $derived(parkedStop?.reportItemId ?? '');
  let keepFinalText = $derived(
    parentMeta?.directCommandResult !== true && !parkedReportId && (isRunning || completionStatus !== 'failure'),
  );
</script>

<div
  class="ao-tool-row @container overflow-hidden"
  data-testid="subagent-group"
  data-tool-kind="robot"
  data-anchor-id={group.anchor.id}
  data-status={statusItem.status}
  data-background={isBackgroundNode ? 'true' : undefined}
>
  {#snippet cardMetrics()}
    {#if toolCountLabel}
      <span
        class="shrink-0 text-[0.625rem] text-fg-hint tabular-nums"
        data-testid="subagent-group-tools"
      >
        {toolCountLabel}
      </span>
    {/if}
    {#if toolCountLabel && tokensLabel}<span aria-hidden="true">·</span>{/if}
    {#if tokensLabel}
      <span
        class="shrink-0"
        data-testid="subagent-group-tokens"
      >
        {tokensLabel}
      </span>
    {/if}
  {/snippet}
  {#snippet cardDetails()}
    {#if parkedStop}
      <span class="block truncate text-[0.6875rem] italic text-fg-subtle" data-testid="subagent-group-parked-status">
        {parkedStopSentence(parkedStop)}
      </span>
    {/if}
    {#if previewText}
      <button
        type="button"
        tabindex="-1"
        disabled={navigationOnly}
        onclick={(event) => preservePaneScrollAnchor(pane, event, toggle)}
        class="block w-full truncate bg-transparent p-0 text-left text-[0.6875rem] text-fg-hint/85 disabled:cursor-default"
        data-testid="subagent-group-preview"
        title={previewText}
      >
        {previewText}
      </button>
    {/if}
  {/snippet}
  <TranscriptDisclosureHeader
    agentLayout
    metrics={toolCountLabel || tokensLabel ? cardMetrics : undefined}
    details={previewText || parkedStop ? cardDetails : undefined}
    expanded={expanded}
    expandable={!navigationOnly}
    controls={groupDomId}
    ariaLabel={`Toggle ${kindLabel} ${agentTitle}${inputDescription ? `: ${inputDescription}` : ''}`}
    testId="subagent-group-toggle"
    class="rounded-[var(--radius-control)] px-1 py-1 hover:bg-surface-2/20"
    onToggle={(event) => preservePaneScrollAnchor(pane, event, toggle)}
  >
    {#snippet icon()}<ToolKindIcon kind="robot" ariaLabel={kindLabel} />{/snippet}
    {#snippet label()}<span data-testid="subagent-group-kind">{kindLabel}</span>{/snippet}
    {#snippet body()}
    <span class="min-w-0 flex-1">
      <span class="flex min-w-0 items-center gap-2">
        <span
          class="min-w-0 truncate text-[0.75rem] text-fg-muted"
          title={agentTitle + (modelLabel ? ` (${modelLabel})` : '')}
          data-testid="subagent-group-label"
        >
          {agentTitle}{#if modelLabel}<span class="ml-1 text-fg-hint normal-case tracking-normal">({modelLabel})</span>{/if}
        </span>
        {#if inputDescription}
          <span class="min-w-0 truncate text-[0.75rem] text-fg-muted/75" data-testid="subagent-group-description">
            {inputDescription}
          </span>
        {/if}
      </span>
    </span>
    {/snippet}
    {#snippet actions()}
      <SubagentCardActions {pane} {parent} {agentTitle} {canBackground} {navigationOnly} bind:backgroundError />
      <ToolHeaderMeta
        statusSlotTestId="subagent-group-status-slot"
        duration={durationMeta}
      >
        {#snippet status()}
          <ToolRowStatusIndicator
            item={statusItem}
            state={isRunning || parkedStop || completionStatus === 'failure' ? indicatorState : null}
            testId="subagent-group-status"
          />
        {/snippet}
      </ToolHeaderMeta>
    {/snippet}
  </TranscriptDisclosureHeader>

  {#if rowError}
    <div class="ml-[5.25rem] compact:ml-5 px-3 pb-1" data-testid="subagent-group-error">
      <RowError tone={rowError.tone} msg={rowError.msg} />
    </div>
  {/if}
  {#if backgroundError}
    <div class="ml-[5.25rem] compact:ml-5 px-3 pb-1" data-testid="subagent-group-background-error">
      <RowError tone="error" msg={backgroundError} />
    </div>
  {/if}
  {#if outputBackfillError}
    <div class="ml-[5.25rem] compact:ml-5 px-3 pb-1" data-testid="subagent-group-output-error">
      <RowError tone="error" msg={outputBackfillError} />
    </div>
  {/if}

  {#if expanded}
    {#if parkedReportId}
      <SubagentParkedReport threadId={parent.threadId} reportItemId={parkedReportId} />
    {/if}
    <AgentDigestTimeline {pane} scopeId={agentScopeRootId(parent)} id={groupDomId}
      viewKey={`card:${group.groupKey}`} digestItemId={completionItem?.id ?? parent.id}
      {keepFinalText} live={isRunning} />
  {/if}
</div>
