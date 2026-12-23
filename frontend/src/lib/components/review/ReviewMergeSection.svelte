<script lang="ts">
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import Button from '../primitives/Button.svelte';
  import Icon from '../primitives/Icon.svelte';
  import Menu from '../primitives/Menu.svelte';
  import MenuDivider from '../primitives/MenuDivider.svelte';
  import MenuItem from '../primitives/MenuItem.svelte';
  import Popover from '../primitives/Popover.svelte';
  import ReviewCollapsibleSection from './ReviewCollapsibleSection.svelte';
  import ReviewDismissPopover from './ReviewDismissPopover.svelte';
  import ReviewManageError from './ReviewManageError.svelte';
  import ReviewMergeMessageEditor from './ReviewMergeMessageEditor.svelte';
  import ReviewResizableBody from './ReviewResizableBody.svelte';
  import { tick } from 'svelte';
  import { SvelteMap } from 'svelte/reactivity';
  import { PR_MANAGE_ACTION_LABEL } from '../../stores/prManage.svelte';
  import { canBypass, dismissibleChangeRequests, methodHasCommitMessage } from '../../utils/prManage';
  import { restorePickerFocus } from '../panes/paneComposerFocus';
  import { handleExternalURL } from '../../stores/externalLinks';
  import { relativeTime } from '../../utils/format';
  import { authorDisplayName } from '../../utils/reviewIdentity';
  import { READINESS_PILL_CLASS, mergeMethodLabel, mergeQueueNoun, mergeQueuePlace, readinessPill } from '../../utils/reviewReadiness';
  import type { PopoverCloseReason } from '../../utils/popoverOwnership';
  import type { ReviewPaneState } from '../../stores/reviewPane.svelte';
  import type { CIJob, MergeBlocker, PRDetail } from '../../types/models';

  // The Merge section: the overview's first collapsible and the one home
  // of approve, merge and auto-merge on every surface. The header reads
  // the readiness pill (the same one the title bar's refs line carries),
  // Approve or Unapprove, and the Merge menu; the body lists what stands
  // in the way, each blocker beside its fix, then what is already met,
  // so the section is never empty. Nothing here is optimistic: every
  // action asks the forge, the pump polls, and the rows follow the
  // forge's answer (docs/specs/pull-requests.md).

  interface Props {
    review: ReviewPaneState;
    detail: PRDetail;
    /** A checkout exists, so conflicts can open in the conflict view. */
    hasWorkspace?: boolean;
  }

  let { review, detail, hasWorkspace = false }: Props = $props();

  const pill = $derived(readinessPill(detail));
  const readiness = $derived(detail.readiness);
  const merge = $derived(detail.merge);
  const mergeState = $derived(readiness?.state ?? '');
  const settledPR = $derived(mergeState === 'merged' || mergeState === 'closed');
  const armed = $derived(merge?.autoMerge ?? null);
  const pending = $derived(review.mergeAction);
  const withheld = $derived(review.mergeWithheldReason);
  const busy = $derived(pending !== null || withheld !== null);
  const blockers = $derived<readonly MergeBlocker[]>(readiness?.blockers ?? []);
  const settled = $derived<readonly MergeBlocker[]>(readiness?.settled ?? []);
  const methods = $derived<readonly string[]>(merge?.methods?.length ? merge.methods : ['merge']);

  // The selected method lives in the review state with the commit
  // message, so a remount keeps both, and the editor shows the same one a
  // merge sends (stores/prMergeMessage.svelte.ts). The branch delete
  // toggle is the section's own.
  let pickedDelete: boolean | null = $state(null);
  const method = $derived(review.manage.mergeMessage.method);
  const deleteBranch = $derived(merge?.deleteBranchOffered ? (pickedDelete ?? merge.deleteBranchDefault) : false);

  // Unapprove shows while the forge would withdraw the standing approval.
  const showApprove = $derived(!settledPR && !!merge && (merge.viewerApproved ? merge.viewerCanUnapprove : merge.viewerCanApprove));
  const cannotUnapprove = $derived(!settledPR && merge?.viewerApproved && !merge.viewerCanUnapprove ? (merge.cannotUnapproveReason ?? null) : null);
  const showMerge = $derived(!settledPR && !!merge && merge.viewerCanMerge);
  const canMergeNow = $derived(mergeState === 'ready' && armed === null);
  const canAutoMerge = $derived(!!merge?.autoMergeAvailable && armed === null && mergeState !== 'ready' && mergeState !== 'draft');
  // A target branch that merges through a queue (a GitLab merge train, a
  // GitHub merge queue):
  // Merge now adds the PR to it and auto-merge adds it once ready, so the
  // labels say so; armed and queued, the PR's place shows.
  const queue = $derived(merge?.queue?.required ? merge.queue : null);
  const queueNoun = $derived(mergeQueueNoun(review.prRef?.forge));
  // A queue that offers no method (GitHub's: its configuration sets it)
  // shows none and is sent none.
  const queueSetsMethod = $derived(!!queue && !merge?.methods?.length);
  const sentMethod = $derived(queueSetsMethod ? '' : method);
  const queued = $derived(!!armed && !!queue?.queued);
  const queuePlace = $derived(queued ? mergeQueuePlace(queue?.position, queue?.size) : '');
  const nowLabel = $derived(queue ? `Add to ${queueNoun}` : 'Merge now');
  const autoLabel = $derived(queue ? `Add to ${queueNoun} when ready` : 'Auto-merge when ready');
  const mergeLabel = $derived.by(() => {
    if (queued) return `In ${queueNoun}`;
    if (armed) return 'Auto-merge set';
    if (queue) return canMergeNow || !canAutoMerge ? nowLabel : autoLabel;
    if (canMergeNow || !canAutoMerge) return 'Merge';
    return autoLabel;
  });
  // The phone's row has no room for the long labels.
  const compactMergeLabel = $derived.by(() => {
    if (queued) return 'Queued';
    if (mergeLabel === autoLabel) return queue ? 'When ready' : 'Auto-merge';
    if (mergeLabel === nowLabel) return `Add to ${queueNoun.replace('merge ', '')}`;
    return mergeLabel;
  });
  const mergePending = $derived(pending === 'merge' || pending === 'auto_merge' || pending === 'cancel_auto_merge');
  const approvePending = $derived(pending === 'approve' || pending === 'unapprove');
  // "Merge now" names what it waits for while blocked.
  const blockedSummary = $derived(blockers.map((blocker) => blocker.text).join(' · '));

  // The management actions this section hosts: the changes_requested
  // row's Dismiss (GitHub) and Bypass (GitLab), and the commit message.
  const manage = $derived(review.manage);
  const manageBlocked = $derived(manage.blockedReason);
  const message = $derived(manage.mergeMessage);
  // A queue writes its own commit message (GitLab's train takes none).
  const offerMessage = $derived(!!detail.manage && !queue && methodHasCommitMessage(method));
  // Edited text stays on screen after its method stopped making a commit,
  // so it is not lost; the editor says it will not be used.
  const showMessage = $derived(showMerge && armed === null && (offerMessage || message.edited) && message.open);
  const dismissAnchors = new SvelteMap<string, HTMLElement>();
  // The open Dismiss reason: its anchor and whose review it dismisses.
  const dismissing = $derived.by(() => {
    const id = manage.dismissDraft?.reviewId;
    if (!id) return null;
    for (const blocker of blockers) {
      const entry = blocker.changeRequests?.find((each) => each.reviewId === id);
      if (entry) return { anchor: dismissAnchors.get(id), who: authorDisplayName({ authorLogin: entry.authorLogin, authorName: entry.authorName }) };
    }
    return null;
  });

  // Dismiss and Bypass hand focus back when they settle: to the button
  // that opened them while it is still on screen (a failure), else to the
  // section's header (the blocker answered and its row left). Only focus
  // the settle dropped is moved; a reader who went elsewhere keeps theirs.
  let headerToggle: HTMLButtonElement | undefined = $state(undefined);
  // Plain: the settle reads it as of its run.
  let bypassAnchor: HTMLElement | undefined;
  function holdBypassAnchor(node: HTMLElement): () => void {
    bypassAnchor = node;
    return () => {
      if (bypassAnchor === node) bypassAnchor = undefined;
    };
  }
  function focusAfterSettle(opener: HTMLElement | null | undefined): void {
    void tick().then(() => {
      const active = document.activeElement;
      if (active && active !== document.body) return;
      const target = opener?.isConnected ? opener : headerToggle;
      target?.focus({ preventScroll: true });
    });
  }
  let dismissOpenFor: string | null = null;
  $effect(() => {
    const id = manage.dismissDraft?.reviewId ?? null;
    const was = dismissOpenFor;
    dismissOpenFor = id;
    if (was !== null && id === null) focusAfterSettle(dismissAnchors.get(was)?.querySelector('button'));
  });
  let bypassWasPending = false;
  $effect(() => {
    const now = manage.pending?.kind === 'bypass';
    const was = bypassWasPending;
    bypassWasPending = now;
    if (was && !now) focusAfterSettle(bypassAnchor?.querySelector('button'));
  });

  function commitMessage() {
    return showMessage && !queue ? message.commitMessage : undefined;
  }

  function openMessage(): void {
    menuOpen = false;
    review.setMergeOpen(true);
    message.openEditor();
  }

  async function messageClosed(): Promise<void> {
    await tick();
    triggerEl?.focus({ preventScroll: true });
  }

  let menuOpen = $state(false);
  let triggerEl: HTMLButtonElement | undefined = $state(undefined);

  function closeMenu(reason?: PopoverCloseReason): void {
    menuOpen = false;
    restorePickerFocus(reason, { triggerEl });
  }

  function pickAndClose(action: () => void): void {
    menuOpen = false;
    action();
  }

  function time(at: string | undefined): string {
    const ms = Date.parse(at ?? '');
    return Number.isNaN(ms) ? '' : relativeTime(ms);
  }

  async function openURL(url: string | undefined): Promise<void> {
    if (!url) return;
    await handleExternalURL(url);
  }

  // The pipeline's job that explains a checks blocker: a failed one, else
  // one still running; the log opens in the pane. Without one the
  // forge's page is the answer.
  function pipelineJob(): { stageName: string; job: CIJob } | null {
    let running: { stageName: string; job: CIJob } | null = null;
    for (const stage of review.ciPipeline?.stages ?? []) {
      for (const job of stage.jobs) {
        if (job.status === 'failed' && job.logsAvailable) return { stageName: stage.name, job };
        if (!running && job.status === 'running' && job.logsAvailable) running = { stageName: stage.name, job };
      }
    }
    return running;
  }

  interface RowAction {
    label: string;
    testid: string;
    run: () => void;
    /** Reads as a merge action (disabled while one is in flight). */
    merge?: boolean;
    /** The same write is pending from the title bar's menu. */
    held?: boolean;
  }

  // Each blocker kind's fix, when this viewer has one.
  function blockerAction(blocker: MergeBlocker): RowAction | null {
    switch (blocker.kind) {
      case 'approvals':
        if (merge?.viewerCanApprove && !merge.viewerApproved) {
          return { label: 'Approve', testid: 'review-merge-row-approve', run: () => { void review.approvePR(); }, merge: true };
        }
        return null;
      case 'checks': {
        const job = pipelineJob();
        if (job) return { label: 'Open pipeline', testid: 'review-merge-row-pipeline', run: () => review.openCIJobLog(job.stageName, job.job) };
        const url = blocker.url || review.ciPipeline?.url;
        return url ? { label: 'Open pipeline', testid: 'review-merge-row-pipeline', run: () => { void openURL(url); } } : null;
      }
      case 'threads': {
        const first = review.unresolvedThreads[0];
        return first ? { label: 'Jump', testid: 'review-merge-row-threads', run: () => review.jumpToConversationThread(first.id) } : null;
      }
      case 'conflicts':
        if (hasWorkspace) return { label: 'View conflicts', testid: 'review-merge-row-conflicts', run: () => { void review.openConflictView(); } };
        return blocker.url ? { label: 'Open', testid: 'review-merge-row-conflicts', run: () => { void openURL(blocker.url); } } : null;
      case 'rebase':
        if (merge?.viewerCanUpdateBranch) return { label: 'Update branch', testid: 'review-merge-row-rebase', run: () => { void review.updatePRBranch(); }, merge: true };
        return null;
      case 'draft':
        if (merge?.viewerCanMarkReady) return { label: 'Mark ready', testid: 'review-merge-row-ready', run: () => { void review.markPRReady(); }, merge: true, held: manage.pending?.kind === 'ready' };
        return null;
      default:
        return blocker.url ? { label: 'Open', testid: 'review-merge-row-open', run: () => { void openURL(blocker.url); } } : null;
    }
  }

  // Why a row the forge would let someone fix has no fix for this viewer.
  function blockerReason(blocker: MergeBlocker): { text: string; testid: string } | null {
    if (!merge) return null;
    if (blocker.kind === 'rebase' && !merge.viewerCanUpdateBranch && merge.cannotUpdateBranchReason) {
      return { text: merge.cannotUpdateBranchReason, testid: 'review-merge-cannot-update' };
    }
    if (blocker.kind === 'draft' && !merge.viewerCanMarkReady && merge.cannotMarkReadyReason) {
      return { text: merge.cannotMarkReadyReason, testid: 'review-merge-cannot-ready' };
    }
    return null;
  }

  function blockerDot(blocker: MergeBlocker): string {
    switch (blocker.kind) {
      case 'conflicts':
      case 'changes_requested':
        return 'bg-error';
      case 'checks':
        return review.ciPipeline?.status === 'running' ? 'bg-accent animate-pulse' : 'bg-warning';
      default:
        return 'bg-warning';
    }
  }

  // The merged and closed rows' sentences, so the if-blocks never eat a space.
  const mergedLine = $derived.by(() => {
    const parts = ['Merged'];
    if (detail.mergedBy) parts.push(`by ${detail.mergedBy}`);
    const when = time(detail.mergedAt);
    return when ? `${parts.join(' ')} · ${when}` : parts.join(' ');
  });
  // The armed row's who, how and when, and a queued PR's place.
  const armedLine = $derived.by(() => {
    if (!armed) return '';
    const parts = [authorDisplayName({ authorLogin: armed.byLogin, authorName: armed.byName })];
    if (armed.method) parts.push(mergeMethodLabel(armed.method));
    const when = time(armed.at);
    if (when) parts.push(when);
    return parts.join(' · ');
  });
  const queuedLine = $derived(queuePlace ? `In the ${queueNoun} · ${queuePlace}` : `In the ${queueNoun}`);
  const closedLine = $derived.by(() => {
    const when = time(detail.closedAt);
    return when ? `Closed without merging · ${when}` : 'Closed without merging';
  });
  const rowClass = 'flex min-h-9 items-center gap-2.5 px-3 py-1.5 text-xs';
  const actionClass = 'shrink-0';
  // The trigger is a native button (the menu anchors to it) in the Button
  // primitive's xs clothes.
  const triggerClass = 'inline-flex h-6 shrink-0 items-center justify-center gap-1 whitespace-nowrap rounded-[var(--radius-control)] px-2 text-[0.6875rem] font-medium select-none transition-[color,background-color,border-color,opacity] duration-150 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 disabled:cursor-not-allowed disabled:opacity-50 compact:h-9 compact:px-2.5 compact:select-none';
  const TRIGGER_PRIMARY = 'bg-accent text-surface-0 hover:opacity-90';
  const TRIGGER_SECONDARY = 'border border-border-subtle bg-transparent text-fg-muted hover:border-border hover:bg-surface-2/40 hover:text-fg';
</script>

<ReviewCollapsibleSection
  label="Merge"
  open={review.mergeOpen}
  onToggle={() => review.setMergeOpen(!review.mergeOpen)}
  testid="review-pr-merge"
  bind:toggle={headerToggle}
>
  {#snippet badge()}
    {#if pill}
      <span class="shrink-0 rounded-full px-2 py-px text-[0.625rem] font-normal {READINESS_PILL_CLASS[pill.tone]}" data-testid="review-merge-pill" data-state={pill.state}>{pill.label}</span>
    {/if}
  {/snippet}
  {#snippet trailing()}
    {#if showApprove}
      <Button
        variant="secondary"
        size="xs"
        testId="review-merge-approve"
        loading={approvePending}
        disabled={busy}
        title={withheld ?? (merge?.viewerApproved ? 'Withdraw your approval' : 'Approve this pull request as it is now')}
        ariaLabel={merge?.viewerApproved ? 'Withdraw approval' : 'Approve pull request'}
        onclick={() => { void (merge?.viewerApproved ? review.unapprovePR() : review.approvePR()); }}
      >
        {merge?.viewerApproved ? 'Unapprove' : 'Approve'}
      </Button>
    {/if}
    {#if showMerge}
      <!-- Never disabled while the PR is open: blocked, its first action
           is auto-merge; armed, it cancels. The menu names what each
           row waits for. -->
      <button
        bind:this={triggerEl}
        type="button"
        class="{triggerClass} {canMergeNow && !armed ? TRIGGER_PRIMARY : TRIGGER_SECONDARY} {menuOpen ? 'ring-1 ring-inset ring-border' : ''}"
        aria-label="Merge options"
        title={withheld ?? undefined}
        aria-haspopup="menu"
        aria-expanded={menuOpen}
        aria-busy={mergePending ? 'true' : undefined}
        data-testid="review-merge-trigger"
        disabled={busy}
        onclick={() => { menuOpen = !menuOpen; }}
      >
        {#if mergePending}
          <span class="inline-block size-3 animate-spin rounded-full border border-current border-r-transparent" aria-hidden="true"></span>
        {/if}
        <span class="compact:hidden">{mergeLabel}</span>
        <span class="hidden compact:inline">{compactMergeLabel}</span>
        <Icon icon={ChevronDown} size={12} class="shrink-0 opacity-80" />
      </button>
    {/if}
  {/snippet}
  <ReviewResizableBody
    section="merge"
    fallbackClass="max-h-[min(40vh,22rem)]"
    scrollTop={review.overviewSectionScrollTop('merge')}
    onScrollTop={(px) => review.setOverviewSectionScrollTop('merge', px)}
  >
    <div class="flex flex-col divide-y divide-border-subtle" data-testid="review-merge-rows">
      {#if mergeState === 'merged'}
        <div class={rowClass} data-testid="review-merge-settled" data-kind="merged">
          <span class="size-2 shrink-0 rounded-full bg-accent"></span>
          <span class="min-w-0 flex-1 truncate text-fg">{mergedLine}</span>
        </div>
      {:else if mergeState === 'closed'}
        <div class={rowClass} data-testid="review-merge-settled" data-kind="closed">
          <span class="size-2 shrink-0 rounded-full bg-error"></span>
          <span class="min-w-0 flex-1 truncate text-fg">{closedLine}</span>
        </div>
      {/if}
      {#if armed && !settledPR}
        <div class={rowClass} data-testid="review-merge-armed" data-queued={queued ? 'true' : undefined}>
          <span class="size-2 shrink-0 rounded-full bg-accent"></span>
          <span class="min-w-0 flex-1">
            {#if queued}
              <span class="block truncate text-fg">{queuedLine}</span>
              <span class="block truncate text-[0.6875rem] text-fg-muted compact:whitespace-normal compact:break-words">Added by {armedLine}</span>
            {:else}
              <span class="block truncate text-fg">Auto-merge set by {armedLine}</span>
              {#if queue}
                <span class="block truncate text-[0.6875rem] text-fg-muted compact:whitespace-normal compact:break-words">Joins the {queueNoun} once all checks pass</span>
              {:else if armed.waitsFor}
                <span class="block truncate text-[0.6875rem] text-fg-muted compact:whitespace-normal compact:break-words">Merges once {armed.waitsFor}</span>
              {/if}
            {/if}
          </span>
          {#if armed.canCancel}
            <Button variant="ghost" size="xs" class={actionClass} testId="review-merge-row-cancel-auto" disabled={busy} onclick={() => { void review.cancelPRAutoMerge(); }}>{queued ? 'Remove' : 'Cancel'}</Button>
          {/if}
        </div>
      {/if}
      {#each blockers as blocker, index (`${blocker.kind}:${index}`)}
        {@const action = blockerAction(blocker)}
        {@const reason = action ? null : blockerReason(blocker)}
        <div class={rowClass} data-testid="review-merge-blocker" data-kind={blocker.kind}>
          <span class="size-2 shrink-0 rounded-full {blockerDot(blocker)}"></span>
          <div class="min-w-0 flex-1">
            <span class="block truncate text-fg compact:whitespace-normal compact:break-words" title={blocker.text}>{blocker.text}</span>
            {#if blocker.detail}
              <span class="block truncate text-[0.6875rem] text-fg-muted compact:whitespace-normal compact:break-words" title={blocker.detail}>{blocker.detail}</span>
            {/if}
            {#if blocker.kind === 'changes_requested' && manage.changeRequestError}
              <div class="mt-1" data-testid="review-merge-row-error">
                <ReviewManageError error={manage.changeRequestError} testid="review-merge-change-request-error" />
              </div>
            {/if}
          </div>
          {#if blocker.kind === 'approvals' && merge?.viewerApproved}
            <span class="shrink-0 text-[0.6875rem] text-fg-subtle" data-testid="review-merge-you-approved">you approved</span>
          {:else if blocker.kind === 'approvals' && merge && !merge.viewerCanApprove && merge.cannotApproveReason}
            <!-- The row says why there is no Approve beside it. -->
            <span class="min-w-0 text-[0.6875rem] text-fg-subtle" data-testid="review-merge-cannot-approve">{merge.cannotApproveReason}</span>
          {:else if reason}
            <!-- The row says why there is no fix beside it. -->
            <span class="min-w-0 text-[0.6875rem] text-fg-subtle" data-testid={reason.testid}>{reason.text}</span>
          {/if}
          {#if action}
            <Button variant="ghost" size="xs" class={actionClass} testId={action.testid} disabled={action.held || (action.merge ? busy : false)} onclick={action.run}>{action.label}</Button>
          {/if}
          {#if canBypass(detail, blocker)}
            <span {@attach holdBypassAnchor} class="inline-flex shrink-0">
            <Button
              variant="ghost"
              size="xs"
              class="{actionClass} min-w-16"
              testId="review-merge-row-bypass"
              loading={manage.pending?.kind === 'bypass'}
              disabled={busy || manageBlocked !== null}
              title={withheld ?? manageBlocked ?? 'Merge without the requested changes being addressed'}
              onclick={() => { void manage.bypass(); }}
            >Bypass</Button>
            </span>
          {/if}
          {#if dismissibleChangeRequests(detail, blocker).length === 1}
            {@const entry = dismissibleChangeRequests(detail, blocker)[0]}
            {@render dismissButton(entry.reviewId, authorDisplayName({ authorLogin: entry.authorLogin, authorName: entry.authorName }))}
          {/if}
        </div>
        {#if dismissibleChangeRequests(detail, blocker).length > 1}
          {#each dismissibleChangeRequests(detail, blocker) as entry (entry.reviewId)}
            {@const who = authorDisplayName({ authorLogin: entry.authorLogin, authorName: entry.authorName })}
            <div class="{rowClass} pl-7" data-testid="review-merge-change-request" data-review={entry.reviewId}>
              <span class="min-w-0 flex-1 truncate text-fg-muted">{who} requested changes</span>
              {@render dismissButton(entry.reviewId, who)}
            </div>
          {/each}
        {/if}
      {/each}
      {#each settled as row, index (`s:${row.kind}:${index}`)}
        <div class={rowClass} data-testid="review-merge-settled" data-kind={row.kind}>
          <span class="size-2 shrink-0 rounded-full bg-success"></span>
          <span class="min-w-0 flex-1">
            <span class="block truncate text-fg-muted compact:whitespace-normal compact:break-words" title={row.text}>{row.text}</span>
            {#if row.detail}
              <span class="block truncate text-[0.6875rem] text-fg-subtle compact:whitespace-normal compact:break-words" title={row.detail}>{row.detail}</span>
            {/if}
          </span>
          {#if row.kind === 'approvals' && merge?.viewerApproved && !settledPR}
            <span class="shrink-0 text-[0.6875rem] text-fg-subtle" data-testid="review-merge-you-approved">you approved</span>
          {/if}
        </div>
      {/each}
      {#if !settledPR && merge && !merge.viewerCanMerge && merge.cannotMergeReason}
        <div class={rowClass} data-testid="review-merge-cannot">
          <span class="size-2 shrink-0 rounded-full bg-fg-subtle"></span>
          <span class="min-w-0 flex-1 truncate text-fg-muted compact:whitespace-normal compact:break-words" title={merge.cannotMergeReason}>{merge.cannotMergeReason}</span>
        </div>
      {/if}
      {#if !settledPR && merge && !merge.viewerCanApprove && !merge.viewerApproved && merge.cannotApproveReason && !blockers.some((blocker) => blocker.kind === 'approvals')}
        <div class={rowClass} data-testid="review-merge-cannot-approve">
          <span class="size-2 shrink-0 rounded-full bg-fg-subtle"></span>
          <span class="min-w-0 flex-1 truncate text-fg-muted">{merge.cannotApproveReason}</span>
        </div>
      {/if}
      {#if cannotUnapprove}
        <div class={rowClass} data-testid="review-merge-cannot-unapprove">
          <span class="size-2 shrink-0 rounded-full bg-fg-subtle"></span>
          <span class="min-w-0 flex-1 truncate text-fg-muted compact:whitespace-normal compact:break-words" title={cannotUnapprove}>{cannotUnapprove}</span>
        </div>
      {/if}
      {#if mergeState === 'checking' && blockers.length === 0 && settled.length === 0}
        <div class={rowClass} data-testid="review-merge-checking">
          <span class="size-2 shrink-0 animate-pulse rounded-full bg-accent"></span>
          <span class="min-w-0 flex-1 truncate text-fg-muted">The forge is checking whether this can merge.</span>
        </div>
      {/if}
    </div>
  </ReviewResizableBody>
  {#if showMessage}
    <ReviewMergeMessageEditor {message} merging={mergePending} onClosed={() => { void messageClosed(); }} />
  {/if}
</ReviewCollapsibleSection>

{#snippet dismissButton(reviewId: string, who: string)}
  {@const pendingHere = manage.pending?.kind === 'dismiss' && manage.pending.target === reviewId}
  <span bind:this={() => dismissAnchors.get(reviewId), (el) => { if (el) dismissAnchors.set(reviewId, el); else dismissAnchors.delete(reviewId); }} class="inline-flex shrink-0">
  <Button
    variant="ghost"
    size="xs"
    class="min-w-16"
    testId="review-merge-row-dismiss"
    loading={pendingHere}
    disabled={busy || (manageBlocked !== null && !pendingHere)}
    title={pendingHere ? `${PR_MANAGE_ACTION_LABEL.dismiss}…` : (withheld ?? manageBlocked ?? `Dismiss ${who}'s review`)}
    onclick={() => manage.openDismiss(reviewId)}
  >
    Dismiss
  </Button>
  </span>
{/snippet}

{#if dismissing}
  <ReviewDismissPopover {manage} anchor={dismissing?.anchor} reviewer={dismissing?.who ?? ''} />
{/if}

{#if showMerge}
  <Popover anchor={triggerEl} open={menuOpen} onClose={closeMenu} placement="bottom-end" role="none">
    <Menu ariaLabel="Merge options" onClose={closeMenu} minWidthClass="min-w-[240px]">
      <div data-testid="review-merge-menu">
        {#if !queueSetsMethod}
          {#each methods as candidate, index (candidate)}
            <MenuItem
              label={mergeMethodLabel(candidate)}
              description={index === 0 ? 'project default' : undefined}
              checked={candidate === method}
              testId="review-merge-method-{candidate}"
              onSelect={() => message.pick(candidate)}
            />
          {/each}
        {/if}
        {#if merge?.deleteBranchOffered}
          {#if !queueSetsMethod}
            <MenuDivider />
          {/if}
          <MenuItem
            label="Delete source branch"
            checkbox
            checked={deleteBranch}
            testId="review-merge-delete-branch"
            onSelect={() => { pickedDelete = !deleteBranch; }}
          />
        {/if}
        {#if !queueSetsMethod || merge?.deleteBranchOffered}
          <MenuDivider />
        {/if}
        <MenuItem
          label={nowLabel}
          description={canMergeNow ? undefined : queued ? `in the ${queueNoun}` : armed ? 'auto-merge is set' : blockedSummary || undefined}
          disabled={!canMergeNow}
          testId="review-merge-now"
          onSelect={() => pickAndClose(() => { void review.mergePR({ method: sentMethod, deleteBranch, autoMerge: false, commitMessage: commitMessage() }); })}
        />
        {#if armed}
          <MenuItem
            label={queued ? `Remove from ${queueNoun}` : 'Cancel auto-merge'}
            disabled={!armed.canCancel}
            testId="review-merge-cancel-auto"
            onSelect={() => pickAndClose(() => { void review.cancelPRAutoMerge(); })}
          />
        {:else}
          <MenuItem
            label={autoLabel}
            description={mergeState === 'ready' ? 'already ready' : !merge?.autoMergeAvailable ? 'not available here' : deleteBranch && review.prRef?.forge === 'github' ? 'GitHub keeps the branch' : undefined}
            disabled={!canAutoMerge}
            testId="review-merge-auto"
            onSelect={() => pickAndClose(() => { void review.mergePR({ method: sentMethod, deleteBranch, autoMerge: true, commitMessage: commitMessage() }); })}
          />
        {/if}
        {#if offerMessage && !armed}
          <MenuDivider />
          <MenuItem
            label="Edit commit message…"
            description={message.open ? (message.edited ? 'edited' : 'default') : undefined}
            testId="review-merge-edit-message"
            onSelect={openMessage}
          />
        {/if}
      </div>
    </Menu>
  </Popover>
{/if}
