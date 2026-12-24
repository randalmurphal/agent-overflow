<script lang="ts">
  import { threadMachine } from '../../stores/attachedBackends.svelte';
  import { fade } from 'svelte/transition';
  import type { ErrorSurface } from '../../stores/threadPaneRoles';
  import {
    DismissSessionBanner,
    DismissUnsavedThreadRows,
    GetProviderStatuses,
    ReconnectSession,
    RestartForContext,
  } from '../../stores/bindings';
  import type { SessionBannerKind } from '../../types/events';
  import { userFacingError } from '../../utils/userFacingError';
  import { shownBesideHeadline } from '../../utils/errorReport';
  import ErrorReportActions from '../shared/ErrorReportActions.svelte';
  import ErrorReportDetails from '../shared/ErrorReportDetails.svelte';
  import type { PaneErrorKind } from '../../stores/threadPaneShared';
  import {
    applyProviderStatusesSnapshot,
    getProviderStatus,
    recordProviderStatus,
    type ProviderStatusEvent,
  } from '../../stores/providerStatus.svelte';
  import { handleExternalURL } from '../../stores/externalLinks';
  import { backendById, withBackendTarget } from '../../transport/backends';
  import { scopeGrant } from '../../transport/scopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import {
    recheckProviderAccount,
    recheckResultClearsAuthBanner,
  } from '../../providers/actions';
  import {
    isProviderLoginActive,
    startProviderLogin,
  } from '../../stores/providerAccounts.svelte';
  import { openSettingsOverlay } from '../../stores/settingsOverlay.svelte';
  import { providerSettingsSection } from '../../stores/settingsSections';
  import { isProviderID } from '../../types/providers';
  import {
    getProviderDefinition,
    providerCliLabel,
  } from '../../providers/catalog';

  // The banner's slice of the pane — the error surface role, nothing
  // else. A new pane member use here fails to compile until
  // threadPaneRoles.ts lists it on ErrorSurface.
  let { pane }: { pane: ErrorSurface } = $props();

  let backend = $derived(threadMachine(pane.threadId ?? '', pane.thread?.projectId));
  let reconnecting = $state(false);
  // Rows whose error details are open, by kind.
  let expandedRows = $state<Partial<Record<PaneErrorKind, boolean>>>({});
  let retryingHistory = $state(false);
  let rechecking = $state(false);
  // Reconnecting a provider session is a thread write; rechecking a
  // provider account reads the machine's CLI install and login state, which
  // rides `access:admin` along with the whole provider-account surface. The
  // banners still render — they explain why a thread is stuck — and only
  // the buttons go inert.
  let operateGrant = $derived(scopeGrant('threads:operate', backend));
  let operateUngranted = $derived(operateGrant !== 'granted');
  let accountsGrant = $derived(scopeGrant('access:admin', backend));
  let accountsUngranted = $derived(accountsGrant !== 'granted');

  // Provider-level status is keyed by the pane's current provider. When
  // the pane has no thread yet (boot, between switches) we stay empty.
  // `pane.providerBanner` is the chat-state mirror used by the rewrite;
  // the providerStatus store remains the app-wide cache so thread switches
  // can seed immediately from the last seen event for that provider.
  let providerStatus = $derived.by((): ProviderStatusEvent | null => {
    if (!pane.thread) return null;
    const evt = pane.providerBanner !== undefined
      ? pane.providerBanner
      : getProviderStatus(pane.thread.provider, threadMachine(pane.threadId ?? '', pane.thread.projectId));
    if (!evt) return null;
    // Ready events are clear-banner signals — render nothing.
    return evt.status === 'ready' ? null : evt;
  });

  // One stacked row per stored error kind (session / history-load /
  // general), each with its own action and Dismiss — user ruling
  // 2026-08-25, replacing the single resolved slot whose no-clobber rule
  // silently hid secondary errors. A row in a busy state (reconnecting,
  // retrying) swaps to warning colours and progress copy in place.
  const ERROR_ROW_CLASSES = 'bg-error/15 border-error/30 text-error';
  const BUSY_ROW_CLASSES = 'bg-warning/15 border-warning/30 text-warning';
  function rowBusy(kind: string): boolean {
    return (
      (kind === 'session' && reconnecting) ||
      (kind === 'history-load' && retryingHistory)
    );
  }
  function rowMessage(kind: string, message: string): string {
    if (kind === 'session' && reconnecting) return 'Reconnecting…';
    if (kind === 'history-load' && retryingHistory) return 'Retrying thread history…';
    return message;
  }

  // Status-level banner (install / version / auth) — colour + copy are
  // derived off the status string. Docs link (when present) comes from
  // the Go payload so the frontend can't drift from the URL table.
  let providerBannerClasses = $derived.by(() => {
    if (!providerStatus) return '';
    switch (providerStatus.status) {
      case 'not_found':
      case 'error':
        return 'bg-error/15 border-error/30 text-error';
      case 'version_too_old':
      case 'unauthenticated':
      case 'binary_stale':
      case 'context_pending':
      case 'prompt_stale':
        return 'bg-warning/15 border-warning/30 text-warning';
      default:
        return '';
    }
  });
  const SESSION_BANNER_CLASSES = 'bg-warning/15 border-warning/30 text-warning';

  // The thread-owned rows (stale binary, stale prompt): each is a claim
  // about the running session, answered by the same Restart, and each can be
  // dismissed on its own. A dismiss is backend-owned so every screen on the
  // thread agrees; the backend answers with the withdrawal that removes the
  // row, and the next change raises it again.
  let dismissing = $state<Partial<Record<SessionBannerKind, boolean>>>({});
  function sessionBannerMessage(status: ProviderStatusEvent): string {
    if (status.kind === 'context_pending') return 'Context settings will apply when background work finishes. Restarting stops that work.';
    if (status.kind === 'prompt_stale') return 'System prompt changed. Restart the session to use it.';
    return binaryStaleMessage(status);
  }
  async function handleDismiss(kind: SessionBannerKind) {
    const threadID = pane.threadId;
    if (!threadID || dismissing[kind] || operateUngranted) return;
    dismissing[kind] = true;
    try {
      await DismissSessionBanner(threadID, kind);
      if (pane.threadId === threadID) pane.setSessionBanner(kind, null);
    } catch (err) {
      console.error('Failed to dismiss session banner:', err);
      if (pane.threadId === threadID) pane.setGeneralError(userFacingError(err), err);
    } finally {
      dismissing[kind] = false;
    }
  }

  // Thread errors and notices the backend could not save to history. Not a
  // session claim. A dismiss names the rows on screen, so one that arrived
  // since stays; the backend's push is the only writer of the list, so
  // every screen clears together and a newer push is never undone here.
  // Each entry keeps its own tone; the frame takes the most severe one.
  const UNSAVED_TONE_TEXT: Record<string, string> = { error: 'text-error', warning: 'text-warning' };
  let unsavedFrameClasses = $derived(
    pane.unsavedRows?.rows.some((row) => row.severity === 'error') ? ERROR_ROW_CLASSES : SESSION_BANNER_CLASSES,
  );
  let dismissingUnsaved = $state(false);
  async function handleDismissUnsaved() {
    const threadID = pane.threadId;
    if (!threadID || dismissingUnsaved || operateUngranted) return;
    dismissingUnsaved = true;
    try {
      const displayed = (pane.unsavedRows?.rows ?? []).map((row) => row.id);
      await DismissUnsavedThreadRows(threadID, displayed);
    } catch (err) {
      console.error('Failed to dismiss unsaved rows:', err);
      if (pane.threadId === threadID) pane.setGeneralError(userFacingError(err), err);
    } finally {
      dismissingUnsaved = false;
    }
  }

  // `binary_stale`: the CLI was replaced under a session that is still
  // running the old one. Either version can be missing, so the parenthetical
  // degrades instead of printing half an arrow.
  function binaryStaleMessage(status: ProviderStatusEvent): string {
    const label = providerCliLabel(status.provider);
    const from = (status.sessionVersion ?? '').trim();
    const to = (status.installedVersion ?? '').trim();
    let versions = '';
    if (from && to) versions = ` (${from} → ${to})`;
    else if (to) versions = ` (${to})`;
    else if (from) versions = ` (was ${from})`;
    return `${label} updated${versions}. Restart the session to use it.`;
  }

  let providerBannerMessage = $derived.by(() => {
    if (!providerStatus) return '';
    switch (providerStatus.status) {
      case 'not_found': {
        // Message from Go already names the binary path; the UI decorates
        // with a provider-specific CTA. Fall back to a generic copy when
        // the backend somehow ships an empty message.
        const label = providerCliLabel(providerStatus.provider);
        return providerStatus.message
          || `${label} not found at the configured path.`;
      }
      case 'binary_stale':
      case 'context_pending':
      case 'prompt_stale':
        return sessionBannerMessage(providerStatus);
      case 'version_too_old':
      case 'unauthenticated':
      case 'error':
        return providerStatus.message || 'Provider status error';
      default:
        return providerStatus.message ?? '';
    }
  });

  let primaryActionLabel = $derived.by(() => {
    if (!providerStatus) return '';
    switch (providerStatus.status) {
      case 'not_found':
        // "Install …" points to the install-docs URL supplied by Go. If
        // the backend somehow shipped an empty `actionUrl`, a click on
        // this button would be a silent no-op — hide the affordance
        // entirely rather than lie to the user.
        if (!providerStatus.actionUrl) return '';
        return getProviderDefinition(providerStatus.provider)?.installActionLabel ?? '';
      case 'unauthenticated':
        return 'Recheck';
      default:
        return '';
    }
  });

  // "Not signed in" is the one status with a remedy this banner can start.
  // Recheck stays beside it: a sign-in done elsewhere (another window, the
  // provider's own CLI) is cleared by re-reading, not by signing in again.
  let signingIn = $derived(
    !!providerStatus && isProviderLoginActive(providerStatus.provider, backend),
  );

  async function handleSignIn() {
    const status = providerStatus;
    if (!status || accountsUngranted || signingIn) return;
    // The flow renders on the provider's own Settings page and in the
    // account switcher, both of which own the surface it needs. Opening
    // Settings is what puts the user in front of the link the sign-in is
    // about to produce.
    openSettingsOverlay(
      isProviderID(status.provider) ? providerSettingsSection(status.provider) : undefined, backend,
    );
    await startProviderLogin(status.provider, backend);
  }

  async function handleReconnect(contextRevision?: number | MouseEvent) {
    if (!pane.threadId || reconnecting || operateUngranted) return;
    reconnecting = true;
    try {
      if (typeof contextRevision === 'number') await RestartForContext(pane.threadId, contextRevision);
      else await ReconnectSession(pane.threadId);
      // Only the session row resolves; an orthogonal error's row stays.
      pane.clearPaneError('session');
      // Re-pull from the backend even on success. The backend's
      // CleanupThread synthesizes a truncated provider:turn_completed
      // when triage state was live, but events that fire during the
      // round-trip can race the FE pane's reactive state. Refreshing
      // is the cheap belt-and-braces fix that matches the
      // transport-gap recovery path and clears any stale activeTurn /
      // streaming flags the user might still see.
      await pane.refreshFromBackend();
    } catch (err) {
      console.error('Failed to reconnect:', err);
      // Replace the session row's message so its Reconnect stays offered.
      pane.setPaneError(userFacingError(err), 'session', err);
    } finally {
      reconnecting = false;
    }
  }

  async function handleHistoryRetry() {
    if (retryingHistory) return;
    retryingHistory = true;
    try {
      await pane.retryHistoryLoad();
    } finally {
      retryingHistory = false;
    }
  }

  async function handleRecheckAuth() {
    const status = providerStatus;
    if (!status || rechecking || accountsUngranted) return;
    const target = backend;
    const threadID = pane.threadId;
    rechecking = true;
    try {
      // RecheckProviderAccount evicts the per-process probe cache before
      // re-running the probe — the cached pre-login zero-value would
      // otherwise mask the new auth state for up to 5 minutes.
      const account = await recheckProviderAccount(status.provider, target);
      if (recheckResultClearsAuthBanner(status.provider, account)) {
        const readyStatus: ProviderStatusEvent = {
          provider: status.provider,
          status: 'ready',
          message: '',
          actionable: false,
        };
        recordProviderStatus(readyStatus, target);
        if (pane.threadId === threadID) pane.setProviderBanner(status.threadId ? null : undefined);
      }
    } catch (err) {
      console.error('Failed to recheck provider account:', err);
    } finally {
      rechecking = false;
    }
  }

  // Recheck is also exposed on `not_found` so a user who just ran
  // `npm i -g @anthropic-ai/claude-code` can clear the banner without
  // restarting the app. Re-running the binary detection emits the
  // refreshed provider:status which the store consumes — same path
  // the boot probe takes.
  async function handleRecheckBinary() {
    if (rechecking || accountsUngranted) return;
    const target = backend;
    const targetEntry = backendById(target);
    if (!targetEntry) return;
    rechecking = true;
    try {
      const list = await withBackendTarget(target, () => GetProviderStatuses());
      if (backendById(target) === targetEntry) {
        applyProviderStatusesSnapshot(list, target);
      }
    } catch (err) {
      console.error('Failed to recheck provider status:', err);
    } finally {
      rechecking = false;
    }
  }

  function handlePrimaryAction() {
    if (!providerStatus) return;
    if (providerStatus.status === 'unauthenticated') {
      void handleRecheckAuth();
      return;
    }
    if (providerStatus.actionUrl) {
      void handleExternalURL(providerStatus.actionUrl);
    }
  }
</script>

<!--
  Overlay pattern: both status banners float over the top edge of the chat
  surface instead of reserving layout height. On the happy path nothing
  renders and the timeline sits flush under the header; when a banner shows
  it overlays the top of the message list without changing the scroller's
  clientHeight, so messages never reflow — the property the old reserved
  slots bought, except those held ~36px each (~72px of empty space under
  the header) forever. Anchored to the relative timeline container in
  ChatView, stacking both banners top-down; z-20 matches the
  composer overlay in that container. A shown banner covers the topmost
  rows — intended: scroll up, or dismiss/resolve the banner, to reveal them.
-->
<div
  class="absolute inset-x-0 top-0 z-20 flex flex-col"
  data-testid="provider-status-overlay"
>
  {#if pane.thread}
    {#each pane.sessionBanners as banner (banner.kind)}
      {@const kind = banner.kind as SessionBannerKind}
      <div
        transition:fade={{ duration: 150 }}
        role="alert"
        aria-live="polite"
        data-testid="provider-status-banner"
        data-status={kind}
        data-kind={kind}
        class="border-b {SESSION_BANNER_CLASSES} px-4 py-2 flex items-center gap-2"
      >
        <p class="text-xs flex-1 line-clamp-2" title={sessionBannerMessage(banner)}>
          {sessionBannerMessage(banner)}
        </p>
        <button
          onclick={() => handleReconnect(kind === 'context_pending' ? (banner.revision ?? 0) : undefined)}
          disabled={reconnecting || operateUngranted}
          title={grantBlockedTitle(operateGrant)}
          data-testid="provider-status-restart"
          class="text-xs px-2 py-0.5 compact:px-3 compact:py-2 rounded border border-current/30 hover:bg-fg/10 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed shrink-0 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
        >
          {reconnecting ? 'Restarting…' : 'Restart session'}
        </button>
        <button
          onclick={() => void handleDismiss(kind)}
          disabled={dismissing[kind] || operateUngranted}
          title={grantBlockedTitle(operateGrant) ?? 'Dismiss'}
          data-testid="provider-status-dismiss"
          aria-label="Dismiss"
          class="text-xs hover:opacity-70 cursor-pointer shrink-0 px-1 disabled:opacity-50 disabled:cursor-not-allowed focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50 rounded"
        >
          Dismiss
        </button>
      </div>
    {/each}
  {/if}
  {#if pane.thread && pane.unsavedRows}
    {@const unsaved = pane.unsavedRows}
    <div
      transition:fade={{ duration: 150 }}
      role="alert"
      aria-live="assertive"
      data-testid="unsaved-rows-banner"
      class="border-b {unsavedFrameClasses} px-4 py-2 flex items-start gap-2"
    >
      <div class="flex-1 min-w-0 flex flex-col gap-1">
        <p class="text-xs font-medium">Not saved to this thread's history</p>
        <div class="flex flex-col gap-1 max-h-40 overflow-y-auto">
          {#if unsaved.omitted}
            <p class="text-xs opacity-80" data-testid="unsaved-rows-omitted">
              {unsaved.omitted} earlier {unsaved.omitted === 1 ? 'entry' : 'entries'} not shown.
            </p>
          {/if}
          {#each unsaved.rows as entry (entry.id)}
            <div data-testid="unsaved-row" data-severity={entry.severity} class={UNSAVED_TONE_TEXT[entry.severity] ?? 'text-error'}>
              <p class="text-xs break-words line-clamp-3" title={entry.message}>{entry.message}</p>
              <p class="text-xs opacity-80 break-words line-clamp-2" title={entry.saveError}>
                Could not save: {entry.saveError}
              </p>
            </div>
          {/each}
        </div>
      </div>
      <button
        onclick={() => void handleDismissUnsaved()}
        disabled={dismissingUnsaved || operateUngranted}
        title={grantBlockedTitle(operateGrant) ?? 'Dismiss'}
        data-testid="unsaved-rows-dismiss"
        aria-label="Dismiss"
        class="text-xs hover:opacity-70 cursor-pointer shrink-0 px-1 compact:px-3 compact:py-2 disabled:opacity-50 disabled:cursor-not-allowed focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50 rounded"
      >
        Dismiss
      </button>
    </div>
  {/if}
  {#if providerStatus && pane.thread}
    <div
      transition:fade={{ duration: 150 }}
      role="alert"
      aria-live="polite"
      data-testid="provider-status-banner"
      data-status={providerStatus?.status}
      class="border-b {providerBannerClasses} px-4 py-2 flex items-center gap-2"
    >
      <p class="text-xs flex-1 line-clamp-2" title={providerBannerMessage}>
        {providerBannerMessage}
      </p>
      {#if providerStatus?.status === 'not_found'}
        <button
          onclick={handleRecheckBinary}
          disabled={rechecking || accountsUngranted}
          title={grantBlockedTitle(accountsGrant)}
          data-testid="provider-status-recheck"
          class="text-xs px-2 py-0.5 compact:px-3 compact:py-2 rounded border border-current/30 hover:bg-fg/10 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed shrink-0 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
        >
          {rechecking ? 'Checking…' : 'Recheck'}
        </button>
      {/if}
      {#if providerStatus?.status === 'unauthenticated'}
        <button
          onclick={() => void handleSignIn()}
          disabled={signingIn || accountsUngranted}
          title={grantBlockedTitle(accountsGrant)}
          data-testid="provider-status-signin"
          class="text-xs px-2 py-0.5 compact:px-3 compact:py-2 rounded border border-current/30 hover:bg-fg/10 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed shrink-0 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
        >
          {signingIn ? 'Signing in…' : 'Sign in'}
        </button>
      {/if}
      {#if providerStatus?.actionable && primaryActionLabel}
        <button
          onclick={handlePrimaryAction}
          disabled={rechecking || accountsUngranted}
          title={grantBlockedTitle(accountsGrant)}
          data-testid="provider-status-action"
          class="text-xs px-2 py-0.5 compact:px-3 compact:py-2 rounded border border-current/30 hover:bg-fg/10 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed shrink-0 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
        >
          {rechecking ? 'Checking…' : primaryActionLabel}
        </button>
      {/if}
    </div>
  {/if}

  {#if pane.thread}
    {#each pane.paneErrorList as err (err.kind)}
      <div
        transition:fade={{ duration: 150 }}
        role="alert"
        aria-live="assertive"
        data-testid="pane-error-banner"
        data-kind={err.kind}
        class="border-b {rowBusy(err.kind) ? BUSY_ROW_CLASSES : ERROR_ROW_CLASSES} px-4 py-2"
      >
        <div class="flex items-center gap-2">
          <div class="flex-1 min-w-0">
            <p class="text-xs {expandedRows[err.kind] || err.captured?.report.refusal !== undefined ? 'break-words' : 'line-clamp-2'}" title={rowMessage(err.kind, err.message)}>
              {rowMessage(err.kind, err.message)}
            </p>
            <!-- A computer's refusal of the call says what to do: shown whole (utils/errorReport.ts). -->
            {#if err.captured && shownBesideHeadline(err.captured.report, err.message) !== undefined}
              <p class="mt-0.5 text-xs break-words" data-testid="pane-error-refusal">{shownBesideHeadline(err.captured.report, err.message)}</p>
            {/if}
          </div>
          {#if err.kind === 'session'}
            <button
              onclick={handleReconnect}
              disabled={reconnecting || operateUngranted}
              title={grantBlockedTitle(operateGrant)}
              class="text-xs px-2 py-0.5 compact:px-3 compact:py-2 rounded border border-current/30 hover:bg-fg/10 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed shrink-0 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
            >
              {reconnecting ? 'Reconnecting...' : 'Reconnect'}
            </button>
          {:else if err.kind === 'history-load'}
            <button
              onclick={handleHistoryRetry}
              disabled={retryingHistory}
              class="text-xs px-2 py-0.5 compact:px-3 compact:py-2 rounded border border-current/30 hover:bg-fg/10 cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed shrink-0 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50"
            >
              {retryingHistory ? 'Retrying…' : 'Retry'}
            </button>
          {/if}
          {#if err.captured}
            <ErrorReportActions
              captured={err.captured}
              expanded={expandedRows[err.kind] ?? false}
              onToggle={() => { expandedRows[err.kind] = !expandedRows[err.kind]; }}
            />
          {/if}
          <button
            onclick={() => { expandedRows[err.kind] = false; pane.clearPaneError(err.kind); }}
            class="text-xs hover:opacity-70 cursor-pointer shrink-0 px-1 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50 rounded"
            aria-label="Dismiss Banner"
          >
            Dismiss
          </button>
        </div>
        {#if err.captured && expandedRows[err.kind]}
          <ErrorReportDetails captured={err.captured} />
        {/if}
      </div>
    {/each}
  {/if}
</div>
