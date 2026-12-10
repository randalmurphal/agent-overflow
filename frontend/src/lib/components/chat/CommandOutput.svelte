<script lang="ts">
  import { errString } from '../../utils/errors';
  import type { Snippet } from 'svelte';
  import CopyFooter from './CopyFooter.svelte';
  import { untrack } from 'svelte';
  import type { CommandOutputMeta, Item } from '../../types/models';
  import { chatRowDomId } from '../../utils/chatDomIds';
  import type {
    PaneSession,
    RowUiRegistry,
    ScrollHost,
  } from '../../stores/threadPaneRoles';
  import { deriveCompletionStatus } from '../../utils/toolCompletionStatus';
  import ToolDecisionChip from './ToolDecisionChip.svelte';
  import DevServerChip from './DevServerChip.svelte';
  import { loopbackDevServerURL } from '../../stores/externalLinks';
  import { previewChipFor, previewRouted } from '../../stores/devServers.svelte';
  import { createPayloadExpansion, keepExpandedPayloadFresh } from '../../stores/payloadExpansion.svelte';
  import { formatAttachmentSize } from '../../types/attachment';
  import AnsiText from './AnsiText.svelte';
  import BackgroundTaskLiveTail from './BackgroundTaskLiveTail.svelte';
  import {
    commandDescriptionForItem,
    commandErrorForItem,
    commandTextForItem,
    stripShellWrapper,
  } from './commandDisplay';
  import { createRunningElapsed } from './useRunningElapsed.svelte';
  import { formatDurationMs, formatTimeOfDay } from '../../utils/format';
  import { parseJsonObject } from '../../utils/parseJsonObject';
  import TranscriptDisclosureHeader from './TranscriptDisclosureHeader.svelte';
  import ToolHeaderMeta from './ToolHeaderMeta.svelte';
  import ToolKindIcon from './ToolKindIcon.svelte';
  import ToolRowStatusIndicator from './ToolRowStatusIndicator.svelte';
  import RowError from './RowError.svelte';
  import { indicatorStateForItem, rowErrorForStatus } from '../../utils/chatRowState';
  import { preservePaneScrollAnchor } from './preserveScrollAnchor';
  import { useLeasedItemExpansion } from './useLeasedPayloadExpansion.svelte';
  import { nestedScroll } from '../../utils/scroll/wheelAttribution';
  import Icon from '../primitives/Icon.svelte';
  import SendToBack from '@lucide/svelte/icons/send-to-back';
  import { BackgroundClaudeTask } from '../../stores/bindings';
  import { threadScopeGrant } from '../../transport/entityScopes';
  import { providerHasFeature } from '../../providers/catalog';

  let {
    pane,
    item,
    meta,
    payloadId,
    displayItem,
    statusItem,
    collapsedPreview = '',
    durationLabel = '',
    showTimestamp = true,
    hostActions,
    bodyRequiresPayload = false,
    liveTail = null,
    onExpandedChange,
  }: {
    pane?: PaneSession & RowUiRegistry & ScrollHost;
    item: Item;
    meta?: CommandOutputMeta | null;
    payloadId?: string;
    /** Item used for command extraction and the header description. */
    displayItem?: Item;
    /** Item used for status/badge derivation. Useful for launch+completion pairs. */
    statusItem?: Item;
    /** Short output preview shown under the collapsed header in scoped timeline surfaces. */
    collapsedPreview?: string;
    /** Optional duration/elapsed label rendered in the metadata area. */
    durationLabel?: string;
    /** Tray surfaces show elapsed time instead of the absolute transcript timestamp. */
    showTimestamp?: boolean;
    /** Optional actions rendered outside the disclosure button. */
    hostActions?: Snippet;
    /** Tray rows: the chevron is live only once output (or an output-read
     * state) exists, or a live tail can be followed (`liveTail`). A running
     * background command whose output file the row does not know (a Codex
     * PTY, a Monitor before its first event) reads gray. */
    bodyRequiresPayload?: boolean;
    /** A running Claude background command whose output file the launch
     * row names: the open body shows the command and, under it, the live
     * tail of that file (BackgroundTaskLiveTail) until the completion's
     * payload is loaded. The tray row supplies it; timeline rows never do. */
    liveTail?: { threadId: string; launchId: string } | null;
    /** Reports the body opening and closing to a host that sizes itself
     * around an open body (the tray list grows for an open tail). */
    onExpandedChange?: (expanded: boolean) => void;
  } = $props();
  let effectiveDisplayItem = $derived(displayItem ?? item);
  let effectiveStatusItem = $derived(statusItem ?? item);

  // pane is stable across a row's lifetime; read once via `untrack`.
  const localFallback = untrack(() =>
    pane
      ? null
      : createPayloadExpansion(
          () => payloadId,
          () => item.threadId,
          { payloadVersion: () => item.updatedAt },
        ),
  );
  const expansionRef = useLeasedItemExpansion({
    getPane: () => pane,
    getItem: () => item,
    getFallback: () => localFallback,
  });
  let expansion = $derived(expansionRef.current!);
  let hasPayload = $derived(Boolean(payloadId));
  let itemMeta = $derived(parseJsonObject(item.meta));
  let payloadMeta = $derived(parseJsonObject(item.payloadMeta));
  let statusMeta = $derived(parseJsonObject(effectiveStatusItem.payloadMeta));
  let deferredOutputState = $derived.by(() => {
    if (!itemMeta) return '';
    const state = itemMeta.notification_output_state ?? itemMeta.output_file_state;
    return typeof state === 'string' ? state : '';
  });
  let deferredOutputError = $derived.by(() => {
    if (!itemMeta) return '';
    const error = itemMeta.notification_output_error ?? itemMeta.output_file_error;
    return typeof error === 'string' ? error : '';
  });
  // One derived id for both halves of the disclosure (utils/chatDomIds.ts):
  // the header's `controls` and the body's `id` must be one string.
  let outputDomId = $derived(chatRowDomId(pane, 'cmd-output', payloadId || item.id));
  // Two deriveds, not one: `effectiveDisplayItem` is a fresh object on
  // every streamed upsert, so a single derived re-ran the shell-word
  // split on every chunk of output. The command TEXT is a string, and a derived whose value is
  // unchanged does not wake its dependents, so the strip runs once per
  // distinct command.
  let commandText = $derived(commandTextForItem(effectiveDisplayItem, meta));
  let displayCommand = $derived(stripShellWrapper(commandText));
  let commandDescription = $derived(commandDescriptionForItem(effectiveDisplayItem));
  // commandHeaderText, split as above; the header is the row's find text.
  let headerText = $derived(commandDescription || displayCommand);
  let hasBody = $derived(
    (!bodyRequiresPayload && !!displayCommand)
      || hasPayload
      || liveTail !== null
      || deferredOutputState === 'loading'
      || deferredOutputState === 'error',
  );
  // The live tail stays until the completion's payload is in hand, so the
  // text a reader is following is not replaced by "Loading output…" for
  // the payload round trip; a payload that failed to load shows its error
  // and retry instead.
  let showLiveTail = $derived(
    liveTail !== null && (!hasPayload || (expansion.loading && !expansion.displayData)),
  );
  let isBackgroundedLaunch = $derived(
    effectiveStatusItem.kind === 'tool_call' && effectiveStatusItem.isBackground === true,
  );

  const BASH_ELAPSED_THRESHOLD_MS = 3_000;

  let isRunning = $derived(
    effectiveStatusItem.status === 'running' || effectiveStatusItem.status === 'streaming',
  );

  // Background button (docs/specs/agent-visibility.md Q9): the
  // control-request form of the Claude TUI's Ctrl+B, on a running
  // FOREGROUND Claude Bash launch. Keyed by the launch row id (the
  // tool_use_id, which the `background_tasks` control takes). Codex
  // command rows (`command_execution`) never qualify: backgrounding
  // there is model-initiated (invariant 25), not a client control.
  // BackgroundClaudeTask rides `threads:operate`; a session without it is
  // not offered the control (hidden, like the other rows this button has).
  let canBackground = $derived(
    pane !== undefined &&
      providerHasFeature(pane.thread?.provider, 'taskBackgrounding') &&
      isRunning &&
      threadScopeGrant('threads:operate', item.threadId) === 'granted' &&
      !isBackgroundedLaunch &&
      effectiveStatusItem.kind === 'tool_call' &&
      item.toolName === 'Bash' &&
      parseJsonObject(item.meta)?.subagentBackgroundedAt === undefined,
  );
  let backgrounding = $state(false);
  let backgroundError = $state('');
  async function moveToBackground(): Promise<void> {
    if (backgrounding) return;
    backgrounding = true;
    backgroundError = '';
    try {
      await BackgroundClaudeTask(item.threadId, item.id);
    } catch (err) {
      backgroundError = errString(err);
    } finally {
      backgrounding = false;
    }
  }

  const ticker = createRunningElapsed(
    () => isRunning && durationLabel === '' && !isBackgroundedLaunch,
    () => effectiveStatusItem.createdAt,
    BASH_ELAPSED_THRESHOLD_MS,
  );

  let completedDurationMs = $derived.by<number | null>(() => {
    if (isRunning || isBackgroundedLaunch) return null;
    const created = effectiveStatusItem.createdAt;
    const updated = effectiveStatusItem.updatedAt;
    if (!created || !updated || updated <= created) return null;
    const elapsed = updated - created;
    if (elapsed < BASH_ELAPSED_THRESHOLD_MS) return null;
    return elapsed;
  });

  let time = $derived(formatTimeOfDay(effectiveStatusItem.createdAt));

  // payloadMeta is the canonical status source. Callers may pass a
  // normalized CommandOutputMeta that intentionally contains only the
  // display fields, while raw payloadMeta can also carry snake-case
  // exit/error fields from provider-specific paths.
  let completionStatus = $derived(
    deriveCompletionStatus(effectiveStatusItem, {
      meta: statusMeta ?? (meta as unknown as Record<string, unknown> | undefined),
    }),
  );
  let commandError = $derived.by(() => {
    if (completionStatus !== 'failure') return rowErrorForStatus(effectiveStatusItem.status, 'Command failed');
    const statusError = rowErrorForStatus(effectiveStatusItem.status, 'Command failed');
    if (statusError && effectiveStatusItem.status !== 'errored') return statusError;
    const error = commandErrorForItem(meta, itemMeta, statusMeta ?? payloadMeta);
    return { tone: 'error' as const, ...error };
  });
  let duration = $derived({
    testId: 'command-output-duration',
    label: durationLabel || (completedDurationMs !== null ? formatDurationMs(completedDurationMs) : ticker.label),
  });
  let indicatorState = $derived(
    indicatorStateForItem(effectiveStatusItem, {
      payloadMeta: statusMeta ?? (meta as unknown as Record<string, unknown> | undefined),
    }),
  );
  // Dev-server affordance (internal/triage/dev_server_url.go). The chip
  // shows the URL a server announced; nothing dials it first, because the
  // click is the check.
  //
  // Streaming payload meta is rebuilt from each 100ms flush window, so a
  // startup banner is only present in the window that carried it, and the
  // chip would blink out the moment the server logged its first request.
  // The completion rebuild recomputes the field over the cumulative output
  // and persists it; between those two points the row keeps the last
  // detection. This is last-known-value smoothing of a jittering SERVER
  // field, not remembered reader intent, which is why it lives here rather
  // than in a pane registry: a windowing remount re-reads meta and the
  // persisted value takes over at settle, so nothing is durably lost.
  //
  // `localhost` means the page's own machine only when the command ran
  // there and this session can act there. Anywhere else, a thread on an
  // attached machine or this page read from a browser, the chip comes from
  // that machine's dev-server list instead (previewChipFor).
  let liveDevServerURL = $derived(
    loopbackDevServerURL(meta?.devServerUrl ?? (payloadMeta?.devServerUrl as string | undefined)),
  );
  let lastDevServerURL: string | null = null;
  let detectedDevServerURL = $derived.by(() => (lastDevServerURL = liveDevServerURL ?? lastDevServerURL));
  let threadId = $derived(pane?.threadId ?? '');
  let previewChip = $derived(previewChipFor(threadId, detectedDevServerURL ?? ''));
  let localDevServerURL = $derived(
    detectedDevServerURL && !previewRouted(threadId) ? detectedDevServerURL : null,
  );

  let compactCollapsedPreview = $derived.by(() => {
    const normalized = collapsedPreview.replace(/\s+/g, ' ').trim();
    if (normalized.length <= 160) return normalized;
    return `${normalized.slice(0, 160).trimEnd()}...`;
  });

  keepExpandedPayloadFresh(() => expansion, () => hasPayload);
  $effect(() => {
    const expanded = expansion.expanded;
    untrack(() => onExpandedChange?.(expanded));
  });
</script>

<div class="ao-tool-row overflow-hidden" data-testid="command-output-row">
  {#snippet headerIcon()}
    <span data-testid="command-output-icon"><ToolKindIcon kind="terminal" ariaLabel="bash" /></span>
  {/snippet}

  {#snippet headerLabel()}
    <span data-testid="command-output-label">bash</span>
  {/snippet}

  {#snippet headerBody()}
    <span
      class="min-w-0 flex-1 truncate font-mono text-[0.75rem] text-fg-muted"
      title={displayCommand || undefined}
      data-testid="command-output-command"
      data-find-text
    >
      {headerText}
    </span>
  {/snippet}

  {#snippet headerActions()}
    {#if previewChip}
      <DevServerChip url={previewChip.url} preview={previewChip} />
    {:else if localDevServerURL}
      <DevServerChip url={localDevServerURL} />
    {/if}
    {#if canBackground}
      <button
        type="button"
        onclick={(event) => { event.stopPropagation(); void moveToBackground(); }}
        disabled={backgrounding}
        title="Move to background"
        aria-label="Move command to background"
        data-testid="command-output-background-button"
        class="ao-hover-reveal inline-flex items-center justify-center opacity-0 focus-visible:opacity-100 compact:opacity-100 rounded p-0.5 text-text-secondary hover:text-text-primary cursor-pointer disabled:cursor-default disabled:opacity-40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
      >
        <Icon icon={SendToBack} size={12} />
      </button>
    {/if}
    <ToolDecisionChip decision={effectiveDisplayItem.decision} />
    <ToolHeaderMeta
      statusSlotTestId="command-output-status-slot"
      {duration}
      timestamp={showTimestamp
        ? { testId: 'command-output-time', value: effectiveStatusItem.createdAt, label: time }
        : undefined}
      actions={hostActions}
    >
      {#snippet status()}
        <ToolRowStatusIndicator item={effectiveStatusItem} state={indicatorState} testId="command-output-status" />
      {/snippet}
    </ToolHeaderMeta>
  {/snippet}

  <!-- Header -->
  <TranscriptDisclosureHeader
    expanded={expansion.expanded}
    expandable={hasBody}
    controls={hasBody ? outputDomId : undefined}
    ariaLabel={`Toggle Command Output: ${headerText}`}
    testId="command-output-toggle"
    class="rounded-[var(--radius-control)] px-1 py-1 text-[0.75rem] {hasBody ? 'hover:bg-surface-2/20' : ''}"
    onToggle={(event) => preservePaneScrollAnchor(pane, event, () => expansion.toggle())}
  >
    {#snippet icon()}{@render headerIcon()}{/snippet}
    {#snippet label()}{@render headerLabel()}{/snippet}
    {#snippet body()}{@render headerBody()}{/snippet}
    {#snippet actions()}
      {@render headerActions()}
    {/snippet}
  </TranscriptDisclosureHeader>

  {#if commandError}
    <div class="ml-[5.25rem] compact:ml-5 px-3 pb-1" data-testid="command-output-error">
      <RowError tone={commandError.tone} code={commandError.code} msg={commandError.msg} />
    </div>
  {/if}
  {#if backgroundError}
    <div class="ml-[5.25rem] compact:ml-5 px-3 pb-1" data-testid="command-output-background-error">
      <RowError tone="error" msg={backgroundError} />
    </div>
  {/if}
  {#if compactCollapsedPreview && !expansion.expanded}
    <div class="ml-5 truncate px-3 pb-1 text-[0.6875rem] text-fg-subtle" data-testid="command-output-preview">
      └ {compactCollapsedPreview}
    </div>
  {/if}

  <!-- Output content -->
  {#if showLiveTail && liveTail && expansion.expanded}
    <div id={outputDomId} class="ml-5 border-l border-border-subtle bg-surface-0/35" data-testid="command-output-live-body">
      {#if displayCommand}
        <code class="mx-3 mt-2 block whitespace-pre-wrap break-words border-b border-border-subtle pb-2 font-mono text-[0.6875rem] leading-relaxed text-fg" data-testid="command-output-full-command">{displayCommand}</code>
      {/if}
      <BackgroundTaskLiveTail threadId={liveTail.threadId} launchId={liveTail.launchId} />
    </div>
  {:else if hasBody && expansion.expanded}
    <div id={outputDomId} class="ml-5 border-l border-border-subtle bg-surface-0/35">
      <div class="max-h-96 compact:max-h-none overflow-auto px-3 py-2" use:nestedScroll>
        {#if displayCommand}
          <code class="mb-2 block whitespace-pre-wrap break-words border-b border-border-subtle pb-2 font-mono text-[0.6875rem] leading-relaxed text-fg" data-testid="command-output-full-command">{displayCommand}</code>
        {/if}
        {#if hasPayload && expansion.loading}
          <p class="text-[0.6875rem] text-fg-subtle" role="status" aria-live="polite">Loading output…</p>
        {:else if hasPayload && expansion.error}
          <div class="space-y-2">
            <p class="text-[0.6875rem] text-error" role="alert">Failed to load output: {expansion.error}</p>
            <button
              type="button"
              class="text-[0.6875rem] text-accent hover:underline cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 rounded"
              onclick={() => expansion.retry()}
              data-testid="command-output-retry"
            >
              Retry
            </button>
          </div>
        {:else if hasPayload}
          <AnsiText source={expansion.displayData ?? ''} class="text-[0.6875rem] whitespace-pre text-fg-muted leading-relaxed" />
          {#if expansion.hasMore}
            <button
              type="button"
              class="mt-2 inline-flex items-center rounded-[var(--radius-control)] border border-border-subtle px-2 py-1 text-[0.6875rem] text-fg-muted hover:bg-surface-2/40 hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
              onclick={(event) => preservePaneScrollAnchor(pane, event, () => expansion.showFull())}
              data-testid="command-output-show-full"
            >
              Show more output ({formatAttachmentSize(expansion.totalSize)})
            </button>
          {/if}
        {:else if deferredOutputState === 'loading'}
          <p class="text-[0.6875rem] text-fg-subtle animate-pulse" role="status" aria-live="polite">
            Loading…
          </p>
        {:else if deferredOutputState === 'error'}
          <p class="text-[0.6875rem] text-error" role="alert">
            Failed to load: {deferredOutputError || 'Background output could not be loaded.'}
          </p>
        {/if}
      </div>
      {#if !expansion.loading && !expansion.error && expansion.displayData}
        <CopyFooter text={expansion.displayData} label={expansion.hasMore ? 'Copy visible output' : 'Copy output'} />
      {/if}
    </div>
  {/if}
</div>
