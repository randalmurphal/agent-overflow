<script lang="ts" module>
  import { errString } from '../../utils/errors';
  import { retryingLoad } from '../../utils/retryingLoad';
  // The time draft card loads on the first row that shows one; one stable
  // import for every row, tried again after a failed load.
  const loadTimeDraftCard = retryingLoad(() => import('../issues/TimeDraftCard.svelte'));
</script>

<script lang="ts">
  import Bell from '@lucide/svelte/icons/bell';
  import AlertTriangle from '@lucide/svelte/icons/alert-triangle';
  import ClipboardList from '@lucide/svelte/icons/clipboard-list';
  import SearchCheck from '@lucide/svelte/icons/search-check';
  import Inbox from '@lucide/svelte/icons/inbox';
  import ShieldBan from '@lucide/svelte/icons/shield-ban';
  import RotateCcw from '@lucide/svelte/icons/rotate-ccw';
  import AlarmClock from '@lucide/svelte/icons/alarm-clock';
  import TicketCheck from '@lucide/svelte/icons/ticket-check';
  import Clock from '@lucide/svelte/icons/clock';
  import Icon from '../primitives/Icon.svelte';
  import type { Item } from '../../types/models';
  import { parseJsonObject } from '../../utils/parseJsonObject';
  import { getThreadById } from '../../stores/threads.svelte';
  import { openWrittenTicket, type WrittenTicket } from '../../stores/threadTicketLinks.svelte';
  import { threadTrackersOn } from '../../stores/trackers.svelte';
  import { verifiedThreadMachine } from '../../stores/attachedBackends.svelte';
  import { isWarningNotificationKind, notificationKindOf, notificationLine } from '../../utils/notificationKind';

  let { item }: { item: Item } = $props();

  let meta = $derived(parseJsonObject(item.meta));
  let kind = $derived(notificationKindOf(item, meta));
  let icon = $derived.by(() => {
    if (
      kind === 'warning' ||
      kind === 'deprecation_notice' ||
      kind === 'model_verification' ||
      kind === 'model_refusal_fallback' ||
      kind === 'transcript_mirror_degraded' ||
      // Messages parked in Codex's own queue that the running Codex has no
      // API for. Same family as a deprecation notice: nothing is lost, but
      // it stays true until the user upgrades.
      kind === 'codex_queue_unsupported' ||
      // Codex HAS the queue API but could not be asked, so a queued message
      // can be neither confirmed nor returned to the composer until a later
      // session start reads the queue.
      kind === 'codex_queue_unreconciled' ||
      // A posts session runs without its turn-end check.
      kind === 'turn_end_check' ||
      // A posts session's output calls cannot be accepted.
      kind === 'post_caller_unknown'
    ) {
      return AlertTriangle;
    }
    if (kind === 'plan_update') return ClipboardList;
    if (kind === 'review_status') return SearchCheck;
    // A message reached this thread's queue from outside Agent Overflow
    // (`codex queue --thread ...`). Not a warning — nothing is wrong — but it
    // is the one notification that reports someone ELSE acting on this thread,
    // so it gets its own glyph rather than the generic bell.
    if (kind === 'external_queue') return Inbox;
    // A tool call the provider refused before it could ask. Its own glyph
    // because it is the one notification that reports something the model
    // TRIED to do and could not.
    if (kind === 'permission_denied') return ShieldBan;
    if (kind === 'permission_retry') return RotateCcw;
    // A background task's report started a turn on an idle session: the
    // row says what woke it, ahead of the reply it caused.
    if (kind === 'background_wake') return AlarmClock;
    // The agent created or changed tickets through the tracker tools.
    if (kind === 'tracker_write') return TicketCheck;
    // The agent drafted time: its card shows the call's entries.
    if (kind === 'time_draft') return Clock;
    return Bell;
  });
  let isWarning = $derived(isWarningNotificationKind(kind));
  let fallbackReason = $derived.by(() => {
    if (kind !== 'model_refusal_fallback') return '';
    const explanation = typeof meta?.explanation === 'string' ? meta.explanation.trim() : '';
    if (explanation) return explanation;
    const category = typeof meta?.category === 'string' ? meta.category.trim().toLowerCase() : '';
    if (category === 'cyber') return 'Cybersecurity safety classifier';
    if (category === 'bio') return 'Biology safety classifier';
    return category ? `${category} safety classifier` : '';
  });

  // The deciding component's own words ("Denied by alwaysDenyRules:
  // Bash(rm:*)", "Path is outside allowed working directories"). Absent when
  // the CLI sent neither decision_reason nor message.
  let denialReason = $derived.by(() => {
    if (kind !== 'permission_denied') return '';
    return typeof meta?.decisionReason === 'string' ? meta.decisionReason.trim() : '';
  });

  // A workspace-boundary refusal has a different remedy from a rule refusal,
  // and the wrong one fixes nothing: the CLI answers a boundary denial with
  // addDirectories suggestions, never a tool rule.
  let isWorkspaceBoundaryDenial = $derived(
    kind === 'permission_denied' && meta?.workspaceBoundary === true,
  );

  // The woken turn's cause in the task's own words: an agent's report or
  // the Monitor event line. The summary above already names the task.
  let wakeDetail = $derived.by(() => {
    if (kind !== 'background_wake') return '';
    return typeof meta?.detail === 'string' ? meta.detail.trim() : '';
  });

  // permission_retry's display names of the commands a permission-mode change
  // just allowed. Per command NAME — the subtype carries no tool id.
  let retriedCommands = $derived.by<Array<string>>(() => {
    if (kind !== 'permission_retry') return [];
    const raw = meta?.commands;
    if (!Array.isArray(raw)) return [];
    return raw.flatMap((entry) =>
      typeof entry === 'string' && entry.trim() ? [entry.trim()] : [],
    );
  });

  // A tracker write's tickets (trackertools.WriteRow), each with what
  // opens it and the steps applied, by the names the call gave.
  let writtenTickets = $derived.by<Array<WrittenTicket & { applied: string[] }>>(() => {
    if (kind !== 'tracker_write') return [];
    const raw = meta?.tickets;
    if (!Array.isArray(raw)) return [];
    return raw.flatMap((entry) => {
      if (!entry || typeof entry !== 'object' || Array.isArray(entry)) return [];
      const record = entry as Record<string, unknown>;
      const text = (key: string) => (typeof record[key] === 'string' ? (record[key] as string) : '');
      const applied = Array.isArray(record.applied) ? record.applied.filter((s): s is string => typeof s === 'string') : [];
      const ticket = { connection: text('connection'), issue: text('issue'), key: text('key'), title: text('title'), applied };
      return ticket.key && ticket.issue && ticket.connection ? [ticket] : [];
    });
  });

  // A time draft row (trackertools.TimeRow): the call that names its
  // entries, their connection and days; the card reads the entries live.
  let timeDraft = $derived.by<{ call: string; connection: string; days: string[] } | null>(() => {
    if (kind !== 'time_draft') return null;
    const call = typeof meta?.call === 'string' ? meta.call : '';
    const connection = typeof meta?.connection === 'string' ? meta.connection : '';
    const days = Array.isArray(meta?.days) ? meta.days.filter((d): d is string => typeof d === 'string') : [];
    return call && connection ? { call, connection, days } : null;
  });

  function openTicket(ticket: WrittenTicket): void {
    void openWrittenTicket(item.threadId, getThreadById(item.threadId)?.projectId ?? null, ticket);
  }

  let plan = $derived.by<Array<{ step: string; status: string }>>(() => {
    if (kind !== 'plan_update') return [];
    const raw = meta?.plan;
    if (!Array.isArray(raw)) return [];
    return raw.flatMap((entry) => {
      if (!entry || typeof entry !== 'object') return [];
      const record = entry as Record<string, unknown>;
      const step = typeof record.step === 'string' ? record.step : '';
      const status = typeof record.status === 'string' ? record.status : '';
      return step ? [{ step, status }] : [];
    });
  });

  let hookEntries = $derived.by<Array<string>>(() => {
    if (kind !== 'hook') return [];
    const run = meta?.run;
    if (!run || typeof run !== 'object' || Array.isArray(run)) return [];
    const entries = (run as Record<string, unknown>).entries;
    if (!Array.isArray(entries)) return [];
    return entries.slice(0, maxHookEntries).flatMap((entry) => {
      if (!entry || typeof entry !== 'object' || Array.isArray(entry)) return [];
      const record = entry as Record<string, unknown>;
      const text = typeof record.text === 'string' ? record.text.trim() : '';
      if (!text) return [];
      const entryKind = typeof record.kind === 'string' ? record.kind.trim() : '';
      const displayText = truncateText(text, maxHookEntryChars);
      return [entryKind ? `${entryKind}: ${displayText}` : displayText];
    });
  });

  let hiddenHookEntryCount = $derived.by(() => {
    if (kind !== 'hook') return 0;
    const run = meta?.run;
    if (!run || typeof run !== 'object' || Array.isArray(run)) return 0;
    const entries = (run as Record<string, unknown>).entries;
    return Array.isArray(entries) && entries.length > maxHookEntries
      ? entries.length - maxHookEntries
      : 0;
  });

  function statusGlyph(status: string): string {
    if (status === 'completed') return 'x';
    if (status === 'inProgress') return '>';
    return ' ';
  }

  const maxHookEntries = 8;
  const maxHookEntryChars = 300;

  function truncateText(value: string, maxChars: number): string {
    return value.length > maxChars ? `${value.slice(0, maxChars)}...` : value;
  }
</script>

<div
  class="mb-1.5 px-2 py-1 text-[0.6875rem] italic {isWarning ? 'text-warning' : 'text-fg-subtle'}"
  data-testid="notification-row"
  data-notification-kind={kind || undefined}
  role={isWarning ? 'status' : undefined}
>
  <div class="flex items-center gap-1.5">
    <Icon {icon} size={11} strokeWidth={2} class="opacity-70 shrink-0" />
    <span>{notificationLine(item, kind)}</span>
  </div>
  {#if fallbackReason}
    <div class="ml-5 mt-0.5 not-italic text-warning/80">
      Reason: {fallbackReason}
    </div>
  {/if}
  {#if denialReason}
    <div class="ml-5 mt-0.5 not-italic text-warning/80" data-testid="permission-denied-reason">
      Reason: {denialReason}
    </div>
  {/if}
  {#if isWorkspaceBoundaryDenial}
    <div class="ml-5 mt-0.5 not-italic text-warning/80" data-testid="permission-denied-remedy">
      Allowing this needs the directory added to the session, not a tool permission rule.
    </div>
  {/if}
  {#if wakeDetail}
    <div
      class="ml-5 mt-0.5 whitespace-pre-wrap break-words not-italic text-fg-subtle"
      data-testid="background-wake-detail"
    >
      {wakeDetail}
    </div>
  {/if}
  {#if retriedCommands.length > 0}
    <div class="ml-5 mt-1 space-y-0.5 not-italic" data-testid="permission-retry-commands">
      {#each retriedCommands as command}
        <div class="truncate font-mono text-[0.6875rem] text-fg-subtle">
          {command}
        </div>
      {/each}
    </div>
  {/if}
  {#if writtenTickets.length > 0}
    {@const trackersEnabled = threadTrackersOn(item.threadId)}
    <div class="ml-5 mt-1 space-y-0.5 not-italic" data-testid="tracker-write-tickets">
      {#each writtenTickets as ticket (ticket.connection + '/' + ticket.issue + '/' + ticket.key)}
        <div class="flex min-w-0 items-baseline gap-1.5 text-[0.6875rem] text-fg-subtle" data-testid="tracker-write-ticket">
          {#if trackersEnabled}
            <button
              type="button"
              class="shrink-0 cursor-pointer rounded font-mono text-accent underline-offset-2 hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50 compact:select-none"
              title={`Open ${ticket.key}`}
              onclick={() => openTicket(ticket)}
            >{ticket.key}</button>
          {:else}
            <span class="shrink-0 font-mono text-fg-muted">{ticket.key}</span>
          {/if}
          {#if ticket.title}<span class="min-w-0 truncate">{ticket.title}</span>{/if}
          {#if ticket.applied.length > 0}
            <span class="shrink-0 text-fg-hint">· {ticket.applied.join(', ')}</span>
          {/if}
        </div>
      {/each}
    </div>
  {/if}
  {#if timeDraft}
    {@const row = timeDraft}
    {#if threadTrackersOn(item.threadId)}
      {#await loadTimeDraftCard()}
        <div class="ml-5 mt-1 not-italic text-fg-subtle" data-testid="time-draft-card-loading">Opening the drafted time…</div>
      {:then mod}
        <mod.default backend={verifiedThreadMachine(item.threadId)} thread={item.threadId} call={row.call} connection={row.connection} days={row.days} />
      {:catch err}
        <div class="ml-5 mt-1 not-italic text-error" role="alert" data-testid="time-draft-card-load-error">The drafted time could not load: {errString(err)}. Reload the window to try again.</div>
      {/await}
    {:else}
      <div class="ml-5 mt-1 not-italic text-fg-subtle" data-testid="time-draft-card-disabled">Issue trackers are turned off in Settings &gt; Experimental.</div>
    {/if}
  {/if}
  {#if plan.length > 0}
    <div class="ml-5 mt-1 space-y-0.5 not-italic">
      {#each plan as step}
        <div class="truncate font-mono text-[0.6875rem] text-fg-subtle">
          [{statusGlyph(step.status)}] {step.step}
        </div>
      {/each}
    </div>
  {/if}
  {#if hookEntries.length > 0}
    <div class="ml-5 mt-1 space-y-0.5 not-italic">
      {#each hookEntries as entry}
        <div class="truncate font-mono text-[0.6875rem] text-fg-subtle">
          {entry}
        </div>
      {/each}
      {#if hiddenHookEntryCount > 0}
        <div class="truncate font-mono text-[0.6875rem] text-fg-hint">
          +{hiddenHookEntryCount} more
        </div>
      {/if}
    </div>
  {/if}
</div>
