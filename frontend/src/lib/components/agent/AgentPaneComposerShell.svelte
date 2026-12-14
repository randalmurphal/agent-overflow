<script lang="ts">
  import { errString } from '../../utils/errors';
  import { subagentExecutionItem } from '../../stores/codexSubagentRuntime';
  // The pane shares composer controls but remains read-only. Execution
  // metadata owns Codex liveness; scoped turn/interrupt is its Stop action.
  import type { Item } from '../../types/models';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import ProviderIcon from '../shared/ProviderIcon.svelte';
  import RowError from '../chat/RowError.svelte';
  import SendButton from '../composer/toolbar/SendButton.svelte';
  import ComposerWorkspaceStrip from '../composer/ComposerWorkspaceStrip.svelte';
  import WorkingChip from '../composer/WorkingChip.svelte';
  import { activityRailChipClasses, activityRailRowClasses } from '../composer/activityRailClasses';
  import { createBackgroundController } from '../composer/activityRailBackground.svelte';
  import ActivityRailSegmentToggle from '../composer/ActivityRailSegmentToggle.svelte';
  import SendToBack from '@lucide/svelte/icons/send-to-back';
  import ActivityRailDetails from '../composer/ActivityRailDetails.svelte';
  import ActivityRailBackgroundBody from '../composer/ActivityRailBackgroundBody.svelte';
  import { createTrayTaskMemo, scopedTrayTasks } from '../../utils/backgroundTray';
  import { liveSubagentRunState } from '../../stores/subagentRunState.svelte';
  import { onMount } from 'svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { createSharedNowClock } from '../chat/useRunningElapsed.svelte';
  import { formatElapsedSeconds } from '../../utils/format';
  import { StopClaudeTask, StopCodexSubagent } from '../../stores/bindings';
  import { addToast } from '../../stores/toast.svelte';
  import { extractClaudeTaskID } from '../../utils/claudeTaskMeta';
  import { parseJsonObject } from '../../utils/parseJsonObject';
  import { formatTokens } from '../../utils/format';
  import { displayModelLabel } from '../../utils/modelLabels';
  import { getProviderDefinition, providerHasFeature, providerLabel } from '../../providers/catalog';
  import { liveSubagentProgress } from '../../stores/subagentProgress.svelte';
  import { resolveSubagentProgress } from '../../utils/subagentProgress';
  import {
    deriveClaudeSubagentEffort,
    deriveClaudeSubagentEffortAlternatives,
    deriveClaudeSubagentModel,
    readClaudeSubagentInput,
  } from '../../utils/claudeSubagentLabel';
  import { claudeThreadSubagentEffortLabel, subagentEffortLabel } from '../../stores/subagentEffort';
  import {
    claudeResumeCarrierIdentity,
    codexSubagentLaunchInfo,
    isClaudeResumeCarrierItem,
    subagentLaunchInfo,
    subagentProvider,
    type SubagentLaunchContext,
  } from '../../utils/subagentLaunch';

  let {
    threadId,
    pane,
    scopeId,
    onOpenAgent,
    launch,
    lifecycle,
    lifecycleCompletion,
    hasChildren,
  }: {
    threadId: string;
    /** Source thread pane; the workspace strip renders ITS facts. */
    pane: ThreadPane | undefined;
    /** The agent the pane shows; its tray lists the rows under it. */
    scopeId: string;
    /** Descends into an agent listed on the tray. */
    onOpenAgent: (scopeId: string, label: string) => void;
    /**
     * The scope root: what the agent IS. Name, model, effort and the
     * provider chip read this row. Undefined when the pane restored onto
     * a scope whose launch has not paged in yet.
     */
    launch: Item | undefined;
    /**
     * What the agent is DOING: the launch, or the latest §E6 resume
     * carrier bound to it (stores/agentScopeView.svelte.ts). Run state,
     * elapsed, progress ticks and Stop all read this row, because a
     * resumed agent's root settled when its FIRST round did.
     */
    lifecycle: Item | undefined;
    lifecycleCompletion: Item | undefined;
    hasChildren: boolean;
  } = $props();

  let runtimeLabel = $derived.by(() => {
    const runtime = parseJsonObject(lifecycle?.meta)?.codex_runtime as Record<string, unknown> | undefined;
    const flags = runtime?.activeFlags;
    if (!Array.isArray(flags)) return undefined;
    if (flags.includes('waitingOnApproval')) return 'Waiting for approval';
    if (flags.includes('waitingOnUserInput')) return 'Waiting for input';
    return undefined;
  });
  let statusItem = $derived(subagentExecutionItem(lifecycle, lifecycleCompletion));
  let isRunning = $derived(
    statusItem !== undefined &&
      (statusItem.status === 'running' || statusItem.status === 'streaming'),
  );

  // Identity falls back to the lifecycle row when the root is not loaded:
  // a resume carrier carries the original agent's `subagent_type`,
  // `subagent_model` and description, so the chips stay right even on a
  // pane restored above its launch.
  let identity = $derived(lifecycle?.toolName === 'collab_agent' ? lifecycle : launch ?? lifecycle);
  let payloadMeta = $derived(identity ? parseJsonObject(identity.payloadMeta) : null);
  let parentMeta = $derived(identity ? parseJsonObject(identity.meta) : null);
  let inputObject = $derived(readClaudeSubagentInput(payloadMeta, parentMeta));
  let launchCtx = $derived<SubagentLaunchContext>({
    hasChildren: () => hasChildren,
    threadProvider: pane?.thread?.provider,
  });
  let launchInfo = $derived(identity ? subagentLaunchInfo(identity, launchCtx) : null);
  let provider = $derived(subagentProvider(pane?.thread?.provider, launchInfo));
  let reportsModel = $derived(providerHasFeature(provider, 'subagentsReportModel'));
  let codexInfo = $derived(
    identity && launchInfo?.provider === 'codex' ? codexSubagentLaunchInfo(identity) : null,
  );
  // The model EITHER row names, never the thread's when one of them does:
  // a resume carrier is a `SendMessage`, whose input says nothing about
  // the agent, so the Claude reader returns '' for it and the stamped
  // `subagent_model` is the answer. Only when neither names one does the
  // child inherit the live session model; the provider label is the last
  // resort for restored rows whose thread is unavailable.
  let carrierIdentity = $derived(
    lifecycle && isClaudeResumeCarrierItem(lifecycle) ? claudeResumeCarrierIdentity(lifecycle) : null,
  );
  let namedModel = $derived.by(() => {
    if (codexInfo) return codexInfo.model;
    return deriveClaudeSubagentModel(inputObject, parentMeta, identity?.toolName ?? '')
      || (carrierIdentity?.model ?? '');
  });
  // The model the child runs: the named one, else, where the provider does
  // not report the child's own, the live session model it inherits.
  let model = $derived(
    namedModel || (reportsModel ? '' : pane?.effectiveModel || pane?.thread?.model || ''),
  );
  let modelLabel = $derived.by(() => {
    if (model) return displayModelLabel(provider, model);
    return reportsModel ? `${providerLabel(provider)} · Model unavailable` : providerLabel(provider);
  });
  // The effort it runs at, labelled as the effort picker labels it. A
  // resumed round runs at its own carrier's effort, which can differ from
  // the launch's when the session's effort moved before the resume.
  let effortLabel = $derived.by(() => {
    if (codexInfo) return subagentEffortLabel('codex', codexInfo.reasoningEffort, undefined);
    const effort = carrierIdentity
      ? carrierIdentity.effort
      : deriveClaudeSubagentEffort(inputObject, parentMeta, identity?.toolName ?? '');
    if (provider === 'agy') return subagentEffortLabel('agy', effort, undefined);
    const alternatives = carrierIdentity
      ? carrierIdentity.effortAlternatives
      : deriveClaudeSubagentEffortAlternatives(inputObject, parentMeta, identity?.toolName ?? '');
    const threadId = identity?.threadId ?? lifecycle?.threadId ?? '';
    return claudeThreadSubagentEffortLabel(threadId, pane?.thread?.projectId, model, effort, alternatives);
  });

  // The chip's elapsed timer runs from the LIFECYCLE row (the launch, or
  // the resume that started the round now running) on the shared 1Hz
  // clock (one interval for every running timer in the app). The scope's
  // turn facet (agentScopeView) settles the pane's turn on the same
  // start/end pair, so the chip and the response pill never disagree.
  const clock = createSharedNowClock(() => isRunning || trayNeedsClock);

  // The agent's own background tray: the thread's tray rows under this
  // agent (scopedTrayTasks), read by a controller of the pane's own, so
  // the tray does not depend on the source composer being mounted. The
  // clock above runs the rows' elapsed labels and completion retention.
  const bg = createBackgroundController(() => pane, () => clock.now);
  onMount(() => bg.mount());
  const keepTrayRows = createTrayTaskMemo();
  let trayTasks = $derived(keepTrayRows(scopedTrayTasks(bg.tasks, scopeId)));
  let trayRunningCount = $derived(
    trayTasks.filter((task) => task.status === 'running'
      && liveSubagentRunState(bg.threadId, task.launch?.id)?.state !== 'parked').length,
  );
  let trayNeedsClock = $derived(trayTasks.some((task) => task.status === 'running' || task.completion !== null));
  let trayOpen = $state(false);
  let elapsedLabel = $derived.by(() => {
    const start = subagentExecutionItem(lifecycle)?.createdAt ?? 0;
    if (!Number.isFinite(start) || start <= 0) return '0s';
    return formatElapsedSeconds(Math.max(0, Math.floor((clock.now - start) / 1_000)));
  });

  // The subagent's own spend for the strip's usage slot: the live
  // progress tick while running, the persisted final numbers once
  // settled (provider:subagent_progress → meta.subagentProgress).
  // Ticks are addressed to the row the provider bound the task to, which
  // for a resumed round is the carrier. The final numbers sit on that
  // row's completion record once it exists (a detached launch never
  // changes after the spawn), on the row itself for an awaited launch.
  let liveTick = $derived(
    lifecycle ? liveSubagentProgress(lifecycle.threadId, lifecycle.id) : undefined,
  );
  let tokensLabel = $derived.by(() => {
    if (!lifecycle) return '';
    const progress = resolveSubagentProgress(lifecycle, lifecycleCompletion, liveTick, isRunning);
    return progress.totalTokens !== null ? formatTokens(progress.totalTokens) : '';
  });

  let stopTaskId = $derived.by(() => {
    if (!lifecycle || !isRunning) return null;
    if (codexInfo) return lifecycle.id;
    if (getProviderDefinition(provider).backgroundStop !== 'claude-task') return null;
    // Agent/Task launches, a forked Skill, backgrounded Bash, and a
    // SendMessage resume carrier (triage rebinds the fresh task_id onto it)
    // all name a live Claude task. A fork from a CLI that gave it no task
    // (claude-wire.md §E9) and an inline skill carry no task_id. Anything
    // else has no stop primitive.
    const tool = lifecycle.toolName ?? '';
    if (tool !== 'Agent' && tool !== 'Task' && tool !== 'Skill' && tool !== 'Bash' && tool !== 'SendMessage') {
      return null;
    }
    return extractClaudeTaskID(lifecycle);
  });

  let stopping = $state(false);
  let stopError = $state('');
  async function stopTask(taskId: string): Promise<void> {
    if (stopping) return;
    stopping = true;
    stopError = '';
    try {
      const stopped = codexInfo
        ? await StopCodexSubagent(threadId, taskId)
        : await StopClaudeTask(threadId, taskId);
      if (!stopped) addToast('info', 'That task had already ended.');
    } catch (err) {
      stopError = errString(err);
    } finally {
      stopping = false;
    }
  }

  // Non-interactive twin of `composerTriggerClasses`: same footprint and
  // type scale as the model/effort triggers, minus hover/focus states:
  // these are facts, not pickers.
  const chipClasses =
    'inline-flex items-center gap-1.5 rounded-[var(--radius-field)] px-1.5 py-1 text-[0.6875rem] text-fg-muted';
</script>

<footer class="px-3 pb-3 pt-1.5">
  {#if stopError}
    <div class="pb-1.5" data-testid="agent-pane-stop-error">
      <RowError tone="error" msg={stopError} />
    </div>
  {/if}
  <!-- Chrome-twin of Composer.svelte's composer-root card. -->
  <div
    class="select-none overflow-hidden rounded-[var(--radius-composer)] border border-border-subtle bg-card shadow-sheet"
    data-testid="agent-pane-composer-shell"
  >
    <div
      class="relative border-b border-border-subtle"
      role="region"
      aria-label="Agent Activity"
      data-testid="agent-pane-activity-rail"
    >
      {#if isRunning && identity}
        <span
          class="accent-hairline pointer-events-none absolute inset-x-0 top-0 z-10 block h-px"
          aria-hidden="true"
          data-testid="agent-pane-hairline"
        ></span>
      {/if}
      <div class="{activityRailRowClasses} px-3">
        {#if isRunning && identity}
          <WorkingChip
            labelOverride={runtimeLabel}
            showElapsed={(subagentExecutionItem(lifecycle)?.createdAt ?? 0) > 0}
            {threadId}
            pickKey={identity.id}
            {elapsedLabel}
            testIdPrefix="agent-pane-working"
          />
        {:else}
          <!-- Height twin of the chip (Composer's `composer-activity-reserve`
               trick): a zero-width space gives the chip box its line box, so
               the shell's height is the same whether the agent runs or not. -->
          <span class="{activityRailChipClasses} shrink-0" aria-hidden="true" data-testid="agent-pane-activity-reserve">{'\u200B'}</span>
        {/if}
        {#if trayTasks.length > 0}
          <ActivityRailSegmentToggle
            icon={SendToBack}
            name="Background"
            segment="background"
            count={trayTasks.length}
            running={trayRunningCount > 0}
            open={trayOpen}
            onToggle={() => (trayOpen = !trayOpen)}
            controls="agent-pane-background-body"
            testIdPrefix="agent-pane"
          />
        {/if}
        {#if isCompactLayout() && tokensLabel}
          <!-- The strip does not mount under compact; the subagent's spend
               takes the rail's right end, as the thread's chip does in the
               live composer. -->
          <span class="{activityRailChipClasses} ml-auto shrink-0 tabular-nums text-fg-muted" data-testid="agent-pane-usage">{tokensLabel}</span>
        {/if}
      </div>
      <ActivityRailDetails {threadId} surface="agent" open={trayOpen && trayTasks.length > 0}>
        <ActivityRailBackgroundBody
          tasks={trayTasks}
          provider={bg.provider}
          threadId={bg.threadId}
          runningCount={trayRunningCount}
          {pane}
          {onOpenAgent}
          idPrefix="agent-pane"
        />
      </ActivityRailDetails>
    </div>
    <!-- The input is read-only; the rail's tray and Stop stay live. -->
    <div class="px-4 pt-3 pb-2 text-sm text-fg-hint" aria-disabled="true" data-testid="agent-pane-input">
      Read-only agent transcript.
    </div>
    <div class="flex items-center gap-0.5 px-2.5 pb-2 pt-1">
      <span class={chipClasses} data-provider={provider} data-testid="agent-pane-model">
        <ProviderIcon {provider} size={13} />
        <span class="truncate max-w-[200px] text-fg">{modelLabel}</span>
      </span>
      {#if effortLabel}
        <span class={chipClasses} data-testid="agent-pane-effort">{effortLabel}</span>
      {/if}
      <div class="ml-auto flex items-center gap-1.5">
        {#if stopTaskId !== null}
          <div class="flex" data-testid="agent-pane-stop">
            <SendButton
              canSend={false}
              isTurnActive={true}
              onSend={() => {}}
              onInterrupt={() => stopTask(stopTaskId!)}
              interruptLabel="Stop agent"
            />
          </div>
        {/if}
      </div>
    </div>
    {#if pane}
      <ComposerWorkspaceStrip {pane} readonly usageLabel={tokensLabel} />
    {/if}
  </div>
</footer>
