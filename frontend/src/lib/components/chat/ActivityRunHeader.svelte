<script lang="ts">
  // An activity run's header: one line summarising the whole block of tool
  // calls and thinking, and the control that opens and closes it.
  //
  // Present in BOTH states, which is the point. It used to render only while
  // collapsed, so expanding a run made the thing the reader had just clicked
  // disappear and left the invisible rail strip as the only way back — the
  // worst feedback a disclosure control can give. Always-on also means the
  // run has a visible boundary, and that the fold has something that does not
  // move while the clip closes underneath it.
  //
  // Counts alone would not be honest, and that holds while expanded too: an
  // open run mounts only `activityRunWindowRows` of its rows, so a failure or
  // a running tool can sit outside the window exactly the way a collapsed run
  // hides one. The error dot and the named running indicator ride along in
  // both states for the same reason.

  import { untrack } from 'svelte';
  import type {
    PaneSession,
    TimelineSource,
  } from '../../stores/threadPaneRoles';
  import { compositeKey } from '../../utils/compositeKey';
  import type { ActivityRunNode } from '../../utils/subagentGrouping';
  import { agentMessageFromItem } from '../../utils/agentMessage';
  import { threadMachine } from '../../stores/attachedBackends.svelte';
  import { NOTIFICATION_COUNT_KEY, activityRunSummary } from './activityRunSummary';
  import { isOutOfBandLaunchItem } from '../../stores/activityRunStubs';
  import { agentSenderLabel } from './agentThreadOrigin';
  import { notificationLine } from '../../utils/notificationKind';
  import { TOOL_KIND_COLOR_CLASS } from './toolCardHeader';
  import Indicator from './Indicator.svelte';
  import TranscriptDisclosureHeader from './TranscriptDisclosureHeader.svelte';

  let {
    pane,
    run,
    clipId,
    expanded,
    onToggle,
    class: className = '',
  }: {
    pane: PaneSession & TimelineSource;
    run: ActivityRunNode;
    /** The clip this header opens and closes, owned by `ActivityRun`. */
    clipId: string;
    expanded: boolean;
    onToggle: () => void;
    /** Extra classes from `ActivityRun` — the chevron-on-rail alignment
     * lives there, next to the rail offsets it must stay in sync with. */
    class?: string;
  } = $props();

  // Resolved here, not on the node: counts, failure, and the running label
  // all move on ordinary streaming deltas, and only this header reads them.
  //
  // Resolved through a signature cutoff, though, and the signature is now
  // O(1). While a member row streams, the per-item smoother replaces its
  // item object on every reveal tick (~50Hz), which invalidates any
  // derived that reads the member items — but the summary's output
  // depends only on five fields per member, none of which move on a reveal
  // tick. Both halves of that are counters maintained where the change
  // happens: `membershipEpoch` is stamped by the projection when the
  // summary dependencies change, and `memberContentRevision` is bumped by the pane's
  // row-write chokepoints when `activityRunSummaryFieldsChanged` says a
  // dependency's tuple moved. This derived used to rebuild that tuple for every
  // member on every tick — an O(members) walk and string build per run, at
  // reveal cadence, on the longest runs in the thread. The summary body
  // still runs untracked so its item reads don't re-subscribe it to
  // per-tick item replacement.
  // The third signal is pane-global and deliberately so: a wholesale item
  // replacement rewrites content under identical run membership without
  // going through the per-item write path, and it happens at settle/prune
  // cadence rather than per delta.
  // A scoped agent pane has one authoritative outer lifecycle. Once that
  // launch settles, an inner tool row whose result never arrived is unknown,
  // not still running. Keep the row untouched, but stop claiming liveness in
  // the aggregate header. Main-thread runs have no enclosing scope and retain
  // their ordinary per-item status behavior.
  let scopeCanBeRunning = $derived(
    pane.agentScopeRootId === '' || pane.timelineTurns.activeKey !== null,
  );
  // The fourth signal is the registry's windowRevision: the members the pane
  // does NOT hold reach the header through the run's record (`summaryFacts`),
  // and every change to a record bumps windowRevision (without waking headers
  // on unrelated collapse toggles, mount-window scrolls, or focus requests).
  let summaryKey = $derived(compositeKey(
    pane.thread?.provider ?? '',
    run.runId,
    run.membershipEpoch,
    pane.activityRuns.memberContentRevision(run.runId),
    pane.activityRuns.wholesaleGeneration,
    pane.activityRuns.windowRevision,
    scopeCanBeRunning,
  ));
  let summary = $derived.by(() => {
    void summaryKey;
    const needsCovered = untrack(() => {
      const facts = pane.activityRuns.summaryFacts(run.runId);
      return Boolean(
        facts?.unshippedHideableBellTaskIds?.length
        || facts?.shed.some((row) => Boolean(row.hideableBellTaskId)),
      );
    });
    const needsFailedLaunches = untrack(() => {
      const facts = pane.activityRuns.summaryFacts(run.runId);
      if (facts?.unshippedDetachedLaunchIds?.length || facts?.shed.some((row) => Boolean(row.detachedLaunch))) {
        return true;
      }
      return run.summaryItemIds.some((id) => {
        const item = pane.getItemById(id);
        return item !== undefined && isOutOfBandLaunchItem(item);
      });
    });
    // Only subscribe to `pane.structuralItems` when this run actually has an
    // out-of-run bell or detached launch dependency.
    const structural = needsCovered || needsFailedLaunches ? pane.structuralItems : undefined;
    return untrack(() => {
      const items = run.summaryItemIds
        .map((id) => pane.getItemById(id))
        .filter((item) => item !== undefined);
      const facts = pane.activityRuns.summaryFacts(run.runId);
      const covered = needsCovered && structural
        ? pane.activityRuns.coveredTaskIds(structural)
        : undefined;
      const failedLaunches = needsFailedLaunches && structural
        ? pane.activityRuns.failedOutOfRunLaunchIds(structural)
        : undefined;
      const current = activityRunSummary(
        items,
        pane.thread?.provider,
        facts,
        covered,
        failedLaunches,
      );
      return scopeCanBeRunning ? current : { ...current, runningLabel: null };
    });
  });
  // Each term wears its tool's own hue — the same `--ico-*` token the run's
  // own icons use, so the summary is recognisable as the block it describes
  // rather than a grey tally. The count stays muted: the colour identifies
  // WHICH tool, and colouring the number too would just dilute that.
  //
  // Reasoning has no tool name to classify, so it is named by kind. Any tool
  // this build does not know falls out as `generic`, whose token is the
  // ordinary secondary text colour — an unknown tool reads as plain text
  // instead of borrowing a hue that means something else.
  //
  // The notification term takes the warning colour when the run holds a
  // warning: collapsed, the term is all that is left of that row, and a
  // warning is a notice the reader has to act on.
  let terms = $derived(
    summary.counts.entries.map((entry) => ({
      ...entry,
      colorClass: summary.hasWarning && entry.key === NOTIFICATION_COUNT_KEY
        ? 'text-warning'
        : TOOL_KIND_COLOR_CLASS[entry.icon],
    })),
  );
  // A collapsed run of one agent message or notification shows that row's
  // own line, so the reader learns what it says without opening the run; a
  // count would not say. Opened, the row itself shows that line, and the
  // header counts like any run's. Read reactively: the row's facts can be
  // served again by a meta patch, which moves none of the summary's inputs.
  let loneMember = $derived.by(() => {
    if (expanded || summary.loneMemberId === null) return null;
    return pane.getItemById(summary.loneMemberId) ?? null;
  });
  // An agent message reads as its row's folded line does: kind, sender and
  // first line.
  let loneMessage = $derived.by(() => {
    const message = loneMember ? agentMessageFromItem(loneMember) : null;
    if (!loneMember || !message) return null;
    const sender = agentSenderLabel(message.sender, message.senderThread, threadMachine(loneMember.threadId, null));
    return { kindLabel: message.kindLabel, kindTitle: message.kindTitle, sender, firstLine: message.firstLine };
  });
  let loneNotificationLine = $derived(
    loneMember?.kind === 'notification' ? notificationLine(loneMember) : null,
  );
  let headerClass = $derived(className ? `py-0.5 ${className}` : 'py-0.5');
  let ariaLabel = $derived(
    loneMessage
      ? `Expand ${loneMessage.kindTitle} from ${loneMessage.sender}`
      : loneNotificationLine !== null
      ? `Expand notification: ${loneNotificationLine}`
      : `${expanded ? 'Collapse' : 'Expand'} ${summary.counts.total} activity `
        + `${summary.counts.total === 1 ? 'row' : 'rows'}`
        + `${summary.hasWarning ? ', with a warning' : ''}`,
  );
</script>

<TranscriptDisclosureHeader
  {expanded}
  testId="activity-run-header"
  {ariaLabel}
  controls={clipId}
  {onToggle}
  class={headerClass}
>
  {#snippet children()}
    {#if loneMessage}
      <span class="flex min-w-0 flex-1 items-baseline gap-1.5 text-[0.75rem]" data-testid="activity-run-header-message">
        <span class="shrink-0 text-fg-hint" data-testid="activity-run-header-message-kind" title={loneMessage.kindTitle}>{loneMessage.kindLabel}</span>
        <span class="max-w-[45%] shrink-0 truncate font-medium text-fg-muted" data-testid="activity-run-header-message-sender">{loneMessage.sender}</span>
        <span class="min-w-0 flex-1 truncate text-fg-muted/75" data-testid="activity-run-header-message-first-line">{loneMessage.firstLine}</span>
      </span>
    {:else if loneNotificationLine !== null}
      <span
        class="min-w-0 flex-1 truncate text-[0.75rem] {summary.hasWarning ? 'text-warning' : 'text-fg-muted'}"
        data-testid="activity-run-header-notification"
      >{loneNotificationLine}</span>
    {:else}
      <!-- One text run, no gaps: the separators are literal text so the line
           truncates mid-term like the plain string it replaced. -->
      <span class="min-w-0 flex-1 truncate text-[0.75rem] text-fg-muted" data-testid="activity-run-header-counts">
        {#each terms as term, i (term.key)}{i > 0 ? ', ' : ''}{term.count}{' '}<span
            class={term.colorClass}
            data-tool-term={term.label}
          >{term.label}</span>{/each}
      </span>
    {/if}
    {#if summary.hasFailure}
      <span class="flex shrink-0 items-center" data-testid="activity-run-header-failure">
        <Indicator state="error" ariaLabel="Contains a failure" />
      </span>
    {/if}
    {#if summary.runningLabel}
      <span
        class="flex shrink-0 items-center gap-1.5 text-[0.6875rem] text-fg-hint"
        data-testid="activity-run-header-running"
      >
        <Indicator state="running" ariaLabel="Running {summary.runningLabel}" />
        {summary.runningLabel}
      </span>
    {/if}
  {/snippet}
</TranscriptDisclosureHeader>
