<script lang="ts">
  import { errString } from '../../utils/errors';
  import { withForkProgress } from '../../stores/forkPreparation.svelte';
  import { threadScopeGrant } from '../../transport/entityScopes';
  import { onDestroy, onMount, untrack } from 'svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import MessageTimeline from './MessageTimeline.svelte';
  import Composer from '../composer/Composer.svelte';
  import { assistantsOffNote, hiddenAssistantThread, threadComputer } from '../../stores/assistants.svelte';
  import SendQueuePreview from '../composer/SendQueuePreview.svelte';
  import ShellRunCard from '../composer/ShellRunCard.svelte';
  import ProviderStatusBanner from './ProviderStatusBanner.svelte';
  import OwnMemoryBanner from './OwnMemoryBanner.svelte';
  import ThreadTerminalPlacement from '../terminal/ThreadTerminalPlacement.svelte';
  import ChatHeader from './ChatHeader.svelte';
  import ThreadPaneFind from './ThreadPaneFind.svelte';
  import ConfirmDialog from '../shared/ConfirmDialog.svelte';
  import { createComposerDraftStore } from '../../stores/composerDraft.svelte';
  import { registerComposerDraft } from '../../stores/composerDraftRegistry.svelte';
  import {
    ForkThreadFromMessage,
  } from '../../stores/bindings';
  import { persistThreadRead, prependThreadReply, updateThreadReadState } from '../../stores/threads.svelte';
  import { threadRowFrameMark } from '../../stores/threadRowFrames';
  import { getFocusedThreadPaneId, openThreadInPane } from '../../stores/panes.svelte';
  import { revealProject } from '../../stores/sidebarEntryContinuity.svelte';
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import { autoPinNewThread } from '../../stores/threadAutoPin';
  import { getThreadStatus, projectThreadViewed } from '../../stores/threadStatuses.svelte';
  import { hydrateWorktreeSetupForThread } from '../../stores/eventsWorktreeSetup';
  import { hasWorktreeSetupSurface } from '../../stores/worktreeSetup.svelte';
  import type { Item, Thread } from '../../types/models';
  import { userFacingError } from '../../utils/userFacingError';
  import type { UserMessageActions } from './userMessageActions';
  import { createEditResendFlow } from './editResendFlow.svelte';
  import UserMessageEditor from './UserMessageEditor.svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { getChatContentWidthPx } from '../../stores/settings.svelte';
  import { chatColumnStyle } from './chatColumn';
  import { isFocusedPaneAttended } from '../../stores/screenPresence';
  import { providerSupports } from '../../providers/catalog';
  import {
    UI_TRACE_BUILD_GATE,
    isUiRenderTraceEnabled,
    recordUiTrace,
    scheduleDomUiTrace,
    snapshotChatDomForTrace,
  } from '../../utils/uiRenderTrace';
  import { summarizePaneForTrace } from '../../stores/uiTraceFile';
  import { createLifetime } from '../../utils/lifetime';
  import { createAnimationFrameBatcher } from '../../utils/animationFrameBatcher';
  import { motionReduced } from '../../utils/reducedMotion';
  import { measureComposerJumpHeight } from '../composer/composerJumpClearance';
  import { composerHeightClass, composerJumpHeightClass } from '../../utils/composerHeightClass';

  interface Props {
    pane: ThreadPane;
    onPaneDragStart?: (event: DragEvent) => void;
  }

  let { pane, onPaneDragStart }: Props = $props();

  const draft = createComposerDraftStore();
  let releaseComposerDraft: (() => void) | null = null;

  onMount(() => {
    releaseComposerDraft = registerComposerDraft(pane.paneId, draft);
    return () => {
      releaseComposerDraft?.();
      releaseComposerDraft = null;
    };
  });
  let chatRoot: HTMLDivElement | undefined = $state(undefined);
  let chatColumn: HTMLDivElement | undefined = $state(undefined);
  // Initial value matches the typical resting composer height (textarea,
  // toolbar, ComposerWorkspaceStrip) so the first render does not place
  // the last timeline row beneath an unmeasured composer. The
  // ResizeObserver below refines this within one frame.
  let composerHeight = $state(120);
  let composerJumpHeight = $state(120);

  // Keep the space a submitted draft occupied through the first layout of
  // the row replacing it. Releasing against the virtualizer's estimate can
  // clamp the scroller backwards before it measures the actual message.
  // Reserve on the bottom-aligned overlay so its ResizeObserver publishes
  // the release alongside the new row's layout, including instant pinning.
  const draftFrames = createAnimationFrameBatcher('composer: release submitted draft');
  let submittedDraft = $state.raw<{ threadId: string; height: number } | null>(null);
  $effect(() => {
    if (pane.sendAwaitingConfirmation && pane.threadId) {
      // Capture once. The next draft can grow and shrink during the wait.
      submittedDraft = { threadId: pane.threadId, height: untrack(() => composerHeight) };
    } else if (submittedDraft) {
      if (submittedDraft.threadId !== pane.threadId || motionReduced()) {
        submittedDraft = null;
        return;
      }
      let frame = draftFrames.request(() => {
        frame = draftFrames.request(() => { submittedDraft = null; });
      });
      return () => draftFrames.cancel(frame);
    }
  });
  let forkingMessageItemId: string | null = $state(null);
  // Edit-and-resend. The whole flow — stages, the confirm gate, the
  // destructive RPC and every failure branch — lives in
  // `editResendFlow.svelte.ts`; this component keeps the prop wiring, the
  // two invalidation effects and the confirm dialog's markup.
  const editResend = createEditResendFlow({
    getPane: () => pane,
    getComposerDraft: () => draft,
  });
  // Fork-from-message and edit-and-resend are AO-mediated affordances
  // that claude-tui doesn't support (its per-message actions live inside
  // the TUI via take-control) — leaving a handler undefined makes
  // UserMessage drop that button (it derives `canRequestFork` /
  // `canRequestEdit` from `typeof onForkMessage / onEditMessage ===
  // 'function'`), so the gate lands on every rendered user message from
  // this single point. Both share the `fork` capability flag: they are
  // the same message-anchor class and both are off for claude-tui.
  //
  // Both also WRITE the thread (ForkThreadFromMessage, the edit's revert
  // and resend) under `threads:operate`, so a session without it is
  // offered neither: the gate lands here, on the same single point. An
  // ask's copy (Thread.askCopy) takes no message from a person, so it is
  // offered neither, as an agent pane, which passes no actions, is not.
  const askCopy = $derived(Boolean(pane.thread?.askCopy));
  // An assistant's thread while its computer has assistants off stays
  // readable and takes nothing: its composer gives way to a line saying
  // why, and its messages offer no fork, edit or run. An edit open when
  // they go off closes, its text kept in the composer's draft.
  const assistantsOff = $derived(pane.thread ? hiddenAssistantThread(pane.thread) : false);
  $effect(() => {
    if (assistantsOff && editResend.stage !== null) editResend.closeKeepingDraft();
  });
  const supportsMessageAnchorActions = $derived(
    !askCopy
      && !assistantsOff
      && providerSupports(pane.thread?.provider, 'fork')
      && threadScopeGrant('threads:operate', pane.threadId, pane.thread?.projectId) === 'granted',
  );
  // Run on a shell code block runs a command here and sends its output to the
  // thread, so it is offered only to a session granted both, and never in an
  // ask's copy, which takes no message.
  const canRunShell = $derived(
    !askCopy
      && !assistantsOff
      && threadScopeGrant('terminal:operate', pane.threadId, pane.thread?.projectId) === 'granted'
      && threadScopeGrant('threads:operate', pane.threadId, pane.thread?.projectId) === 'granted',
  );
  // On a phone the edit happens in the composer's slot, where the keyboard
  // already fits: the timeline row would sit behind it. The composer stays
  // mounted underneath, hidden, so its draft and prompts survive the edit.
  const editSheetSession = $derived(isCompactLayout() ? editResend.editSession : null);
  // The overlays above the composer share the transcript's column box;
  // the edit sheet takes the composer's (chatColumn.ts).
  const overlayColumnStyle = $derived(chatColumnStyle('overlay', getChatContentWidthPx(), isCompactLayout()));
  const composerColumnStyle = $derived(chatColumnStyle('composer', getChatContentWidthPx(), isCompactLayout()));
  const userMessageActions = $derived<UserMessageActions>({
    onForkMessage: supportsMessageAnchorActions ? forkFromUserMessage : undefined,
    forkingItemId: forkingMessageItemId,
    onEditMessage: supportsMessageAnchorActions ? editResend.open : undefined,
    editSession: editResend.editSession,
  });

  // Compose-overlay ResizeObserver: publishes the composer's actual height
  // to the chat column as a CSS variable. MessageTimeline reads it as the
  // bottom padding of the rendered content so the last row always clears
  // the composer overlay regardless of textarea autosize, attachment tray,
  // approval panel, etc. Decoupled this way, composer growth never alters
  // the scroll surface's `clientHeight` — it only changes how much trailing
  // whitespace sits below the last message.
  function publishComposerHeight(overlay: HTMLDivElement): () => void {
    const compact = isCompactLayout();
    const life = createLifetime();
    let rafId = 0;

    function swapColumnClass(prevClass: string, nextClass: string): void {
      if (!chatColumn || prevClass === nextClass) return;
      chatColumn.classList.remove(prevClass);
      chatColumn.classList.add(nextClass);
    }

    function syncJumpHeight(): void {
      const nextJump = measureComposerJumpHeight(overlay, compact, composerHeight);
      if (nextJump !== composerJumpHeight) {
        const prevJump = composerJumpHeight;
        composerJumpHeight = nextJump;
        swapColumnClass(composerJumpHeightClass(prevJump), composerJumpHeightClass(nextJump));
      }
    }

    function scheduleJumpSync(): void {
      if (rafId !== 0 || life.disposed) return;
      rafId = requestAnimationFrame(() => {
        rafId = 0;
        if (!life.disposed) syncJumpHeight();
      });
    }

    life.add(() => {
      if (rafId !== 0) {
        cancelAnimationFrame(rafId);
        rafId = 0;
      }
    });

    life.observe(new ResizeObserver((entries) => {
      const entry = entries[0];
      if (!entry) return;
      const next = Math.round(entry.contentRect.height);
      if (next > 0 && next !== composerHeight) {
        if (isUiRenderTraceEnabled()) {
          recordUiTrace('chat.composer.height', {
            threadId: pane.threadId,
            prev: composerHeight,
            next,
            delta: next - composerHeight,
          });
        }
        // The controller reads scrollHeight immediately. Install the shared
        // class now so it sees the new padding before Svelte's next flush.
        const prev = composerHeight;
        composerHeight = next;
        swapColumnClass(composerHeightClass(prev), composerHeightClass(next));
        // The controller pins idle layout and preserves live output motion.
        pane.scrollController?.observe('composer-geometry');
      }
      syncJumpHeight();
    }), overlay);

    // Chip additions/removals or text-width changes inside ActivityRail (e.g.
    // Todos appearing, elapsed timer/preview growing, or swapping the idle
    // reserve for ActivityRail) do not change the overlay's outer height.
    life.observe(new MutationObserver((records) => {
      for (const rec of records) {
        if (rec.type !== 'characterData' || rec.target.parentElement?.closest('[data-activity-rail-row]') != null) {
          scheduleJumpSync();
          return;
        }
      }
    }), overlay, {
      childList: true,
      subtree: true,
      characterData: true,
      attributes: true,
      attributeFilter: ['data-density'],
    });

    scheduleJumpSync();
    return life.dispose;
  }
  let lastHydratedThreadId: string | null = null;
  let lastReadMarker: string | null = null;

  $effect(() => {
    const current = pane.threadId;
    if (current === lastHydratedThreadId) return;
    lastHydratedThreadId = current;
    void draft.setThread(current);
  });

  // Keep the active thread stamped as read — both on switch and as turns
  // settle. Without this, the active thread would light up its own
  // "Completed" pill the moment one of its own turns completes.
  // Fire-and-forget: a failed mark-read is a latent sidebar pill, not
  // a user-blocking error.
  //
  // `untrack` around the store writes is load-bearing: updateThreadReadState
  // reads the threads array in order to map-replace the matching row, so
  // without untrack Svelte would register `threads` as a dependency of
  // this effect and loop forever (read → write → re-run).
  $effect(() => {
    const thread = pane.thread;
    if (!thread || !pane.threadId) return;
    // Only the focused pane auto-clears unread/completed state. A turn
    // completing on a thread that's mounted in a background pane must
    // leave the "Completed" attention dot in place so the user can see
    // it from the other pane and decide when to switch over. The gate
    // uses the RESOLVED focus (a focused companion counts as its source
    // thread pane — working in a review pane means viewing the thread).
    // Reading getFocusedThreadPaneId() here registers a reactive dep, so
    // the effect re-runs (and can fire the read-mark) the moment the
    // user focuses this pane. Nor while nobody can see it (page hidden,
    // window behind another app, compact strip on the list or another
    // pane); the attended read re-runs this when they come back.
    if (getFocusedThreadPaneId() !== pane.paneId || !isFocusedPaneAttended()) return;
    // `lastReadAt` belongs in the marker: a wholesale thread replace
    // (transport-gap resync, stale backend snapshot) can move it
    // BACKWARD, and that revert must re-enter the effect body instead
    // of deduping against a run that handled the same completion state.
    const marker = [
      thread.id,
      thread.lastReadAt ?? '',
      thread.latestTurnCompletedAt ?? '',
      thread.attention?.at ?? '',
      thread.hasIncompleteTurn ? 'interrupted' : '',
      thread.hasFailedTurn ? 'failed' : '',
      thread.newestTurnErrorAt ?? '',
      pane.latestSettledTurn?.turnId ?? '',
      pane.latestSettledTurn?.completedAt ?? '',
    ].join(':');
    if (marker === lastReadMarker) return;
    lastReadMarker = marker;
    // Interrupted and Failed are unseen read-state the local marker may
    // already pass (an error the row has no time for), so they always
    // clear locally and always send.
    const forceReadNow = thread.hasIncompleteTurn === true || thread.hasFailedTurn === true;
    // Completion knowledge lives in two places that advance
    // independently: the thread row (turn_completed push / sidebar
    // resync) and the pane's settled-turn record (refreshFromBackend).
    // Take the max — preferring a defined-but-stale row value over a
    // fresher settled turn left the read target behind a completion the
    // user was looking at, so the sidebar "Completed" pill could never
    // clear after the final turn_completed fell into a transport gap.
    // An attention flag its agent raised is read the same way, up to the
    // time it was raised, and an error with no turn of its own up to its
    // time. All of these are the computer's own times: the read carries
    // the newest of them, and the computer's stamp never passes it
    // (MarkThreadReadShown), so news timed after it stays unread when the
    // write runs. Only a row from a computer that predates the error time
    // can force a read with none; such a computer stamps through now
    // whatever the read carries.
    const completions = [
      thread.latestTurnCompletedAt,
      pane.latestSettledTurn?.completedAt,
      thread.attention?.at,
      thread.newestTurnErrorAt,
    ].filter((value): value is number => value !== undefined);
    const readTarget = completions.length > 0
      ? Math.max(...completions)
      : (forceReadNow ? Date.now() : undefined);
    if (readTarget === undefined) {
      // A thread never tracked (a NULL marker, which reads as read) with
      // nothing to read yet gets its baseline from its computer, so the
      // first news after the person looked shows as unread. Nothing local
      // changes.
      if (thread.lastReadAt === undefined) untrack(() => persistThreadRead(thread.id, 0, 0, thread.projectId));
      return;
    }
    if (!forceReadNow && thread.lastReadAt !== undefined && thread.lastReadAt >= readTarget) {
      return;
    }
    // The local marker never moves back: a forced read whose target is
    // behind it (an error the row has no time for) keeps it.
    const readAt = Math.max(readTarget, thread.lastReadAt ?? 0);
    const readPatch = forceReadNow
      ? { lastReadAt: readAt, hasIncompleteTurn: false, hasFailedTurn: false }
      : { lastReadAt: readAt };
    untrack(() => {
      updateThreadReadState(thread.id, readPatch);
      // The sidebar reads lastReadAt from the global threads registry;
      // the pane attention-dot overlay reads it from pane.thread. Both
      // surfaces compute their unread state via the same hasUnread()
      // helper, so they MUST see the same lastReadAt. Update both in
      // the same untrack block, otherwise the pane keeps showing a
      // stale "Completed" dot for the active thread while the sidebar
      // dot correctly clears.
      pane.replaceThread({ ...thread, ...readPatch });
      persistThreadRead(thread.id, readAt, readTarget, thread.projectId);
    });
  });

  // Error and Interrupted pills are attention state, like Completed. Once
  // the user is looking at the thread, the timeline/banner carries the
  // event and the sidebar should stop advertising it as unseen. Pending
  // approvals, user input, and plan-ready remain until the user resolves
  // those actions.
  // The thread's row id as a $derived primitive: `pane.thread` is replaced
  // wholesale on every row sync (activity touch, status patch, the
  // read-mark effect above), so effects that only need the id must not
  // subscribe to the object itself.
  const threadRowId = $derived(pane.thread?.id ?? null);
  const threadWorktreeSetupState = $derived(pane.thread?.worktreeSetupState);

  $effect(() => {
    const threadId = threadRowId;
    if (!threadId) return;
    // Same focus gate as the read-mark effect — background panes
    // should not silently clear error/interrupted attention either.
    if (getFocusedThreadPaneId() !== pane.paneId || !isFocusedPaneAttended()) return;
    // Dependency read: rerun when attention status changes while this thread
    // is already active. projectThreadViewed owns the exact clear policy so
    // masked flags still clear without duplicating priority rules here.
    getThreadStatus(threadId);
    untrack(() => {
      projectThreadViewed(threadId);
    });
  });

  $effect(() => {
    if (!UI_TRACE_BUILD_GATE) return;
    // Summarized before the enabled check, so a trace turned on later
    // records at the pane's next change.
    const state = summarizePaneForTrace(pane);
    if (!isUiRenderTraceEnabled()) return;
    recordUiTrace('chat.state', state);
    scheduleDomUiTrace('chat', 'chat.dom', () => snapshotChatDomForTrace(chatRoot));
  });

  // Terminal threads render a full-pane terminal surface instead of the chat
  // machinery (composer, timeline). No provider session is ever started for
  // these.
  let inTerminalMode = $derived(
    !!pane.thread && pane.thread.mode === 'terminal',
  );

  // Worktree setup: the run streams over its own channel, but a pane mounting
  // after (or reconnecting past) the run has to pull the snapshot. The row's
  // durable state is the gate, so a thread that never had a setup — nearly all
  // of them — costs no RPC. Keyed on the two $derived primitives, not
  // `pane.thread`: `failed` is durable for the thread's life, so an effect
  // subscribed to the object re-snapshotted on every row sync — and each
  // re-hydration buffers live `worktree:setup` frames while its RPC is in
  // flight.
  $effect(() => {
    hydrateWorktreeSetupForThread(
      threadRowId
        ? { id: threadRowId, worktreeSetupState: threadWorktreeSetupState }
        : null,
    );
  });
  const setupKey = $derived(pane.threadId);
  const showWorktreeSetup = $derived(
    !!setupKey && hasWorktreeSetupSurface(setupKey),
  );
  // Imported when the panel first renders, then held: the panel's chunk stays
  // out of the startup graph, and the held promise keeps a stable identity so
  // the {#await} block cannot re-pend and remount the card mid-run.
  let worktreeSetupPanelModule: Promise<typeof import('./WorktreeSetupPanel.svelte')> | null = null;
  function loadWorktreeSetupPanel(): Promise<typeof import('./WorktreeSetupPanel.svelte')> {
    return (worktreeSetupPanelModule ??= import('./WorktreeSetupPanel.svelte'));
  }

  async function forkFromUserMessage(item: Item): Promise<void> {
    const thread = pane.thread;
    if (!thread || forkingMessageItemId) return;
    forkingMessageItemId = item.id;
    try {
      const mark = threadRowFrameMark();
      const created = await withForkProgress(thread, async () => (await ForkThreadFromMessage(thread.id, item.id)) as Thread);
      const pinned = await autoPinNewThread(created);
      if (pane.thread?.id !== thread.id) return;
      const forked = prependThreadReply(pinned, mark);
      if (forked.projectId) revealProject(forked.projectId);
      await openThreadInPane(forked, pane);
      addToast('info', 'Forked from this message into a new thread.');
    } catch (err) {
      addErrorToast(`Fork failed: ${userFacingError(err)}`, err);
    } finally {
      if (forkingMessageItemId === item.id) forkingMessageItemId = null;
    }
  }

  // A thread switch voids the flow at any stage; an anchor row that
  // disappears through another path (a concurrent revert reflected from
  // a second pane) voids it too. Both passes read the
  // pane themselves — deliberately, so the second one only subscribes to
  // `pane.items` while a flow is actually parked against a row.
  $effect(() => {
    editResend.invalidateOnThreadChange();
  });

  $effect(() => {
    editResend.invalidateOnAnchorRemoved();
  });

  onDestroy(() => {
    releaseComposerDraft?.();
    releaseComposerDraft = null;
    void draft.flushPending();
    editResend.destroy();
  });
</script>

{#snippet chatColumnBody()}
  <div
    bind:this={chatColumn}
    data-chat-column
    class="relative flex flex-col min-h-0 flex-1 min-w-0 {composerHeightClass(composerHeight)} {composerJumpHeightClass(composerJumpHeight)}"
  >
    <ChatHeader {pane} {onPaneDragStart} />
    <ThreadPaneFind
      paneId={pane.paneId}
      title={pane.thread?.title || 'Thread'}
      timeline={pane}
      scope={pane.threadId ? { threadId: pane.threadId } : null}
      root={chatColumn ?? null}
    />
    <!-- A standing warning with no dismissal takes its own row, so it never
         covers the start of the conversation the way the overlay banners
         may. -->
    <OwnMemoryBanner thread={pane.thread} />

    <!--
      Single growing region: the timeline takes the entire remaining
      vertical space, and the composer + below-bar float over its bottom.
      Composer growth (textarea autosize, attachment tray, approval
      panels) no longer steals timeline clientHeight — it only updates
      --composer-height, which the timeline reads as bottom padding so
      the last row clears the overlay.
    -->
    <div
      class="relative flex-1 min-h-0 bg-transparent"
      data-testid="chat-timeline-surface"
    >
      <ProviderStatusBanner {pane} />
      <MessageTimeline
        {pane}
        {userMessageActions}
        pendingCut={editResend.pendingCut}
      />
      <div
        class="absolute inset-x-0 bottom-0 z-20 pointer-events-none flex flex-col justify-end"
        style={submittedDraft && submittedDraft.threadId === pane.threadId
          ? `min-height:${submittedDraft.height}px`
          : undefined}
        data-composer-overlay
        data-testid="composer-overlay"
        {@attach publishComposerHeight}
      >
        <div class="mx-auto w-full" style={overlayColumnStyle}>
          <SendQueuePreview {pane} />
          <ShellRunCard {pane} />
        </div>
        {#if showWorktreeSetup && setupKey}
          {#await loadWorktreeSetupPanel() then { default: WorktreeSetupPanel }}
            <WorktreeSetupPanel {setupKey} />
          {:catch err}
            <div class="pointer-events-auto mx-auto w-full pb-2 text-xs text-error" style={overlayColumnStyle}>
              Failed to load worktree setup panel: {errString(err)}
            </div>
          {/await}
        {/if}
        {#if editSheetSession}
          <div class="relative px-6 pb-4 compact:px-2 compact:pb-[max(0.375rem,env(safe-area-inset-bottom))]">
            <div class="pointer-events-auto mx-auto w-full" style={composerColumnStyle} data-testid="composer-edit-sheet">
              <UserMessageEditor
                {pane}
                session={editSheetSession}
                placement="sheet"
                onCancel={editSheetSession.onCancel}
              />
            </div>
          </div>
        {/if}
        {#if assistantsOff}
          <div class="mx-auto w-full pb-4 compact:pb-[max(1rem,env(safe-area-inset-bottom))]" style={overlayColumnStyle}>
            <p class="pointer-events-auto rounded-[var(--radius-field)] border border-border-subtle bg-surface-1 px-3 py-2 text-xs text-fg-muted" data-testid="assistants-off-note">
              {assistantsOffNote(threadComputer(pane.thread?.id ?? ''))}
            </p>
          </div>
        {/if}
        <!-- Hidden rather than unmounted, as under the edit sheet: the
             draft and its prompts survive until assistants are back. -->
        <div class:hidden={editSheetSession !== null || assistantsOff}>
          <Composer
            {pane}
            {draft}
            sendSuspended={editResend.stage === 'executing'}
          />
        </div>
      </div>
    </div>
    <ThreadTerminalPlacement {pane} />
  </div>
{/snippet}

{#if pane.thread && inTerminalMode}
  <!-- Lazy: TerminalView pulls the xterm stack (terminal-vendor +
       TerminalSurface chunks, ~900KB). A static import here would put
       them back in the eager startup graph that LazyThreadTerminalDrawer
       exists to keep them out of. -->
  {#await import('../terminal/TerminalView.svelte')}
    <div class="pane-placeholder flex h-full items-center justify-center text-xs text-fg-muted">Loading terminal...</div>
  {:then { default: TerminalView }}
    <TerminalView {pane} {onPaneDragStart} />
  {:catch err}
    <div class="pane-placeholder flex h-full items-center justify-center text-xs text-error" data-testid="terminal-pane-load-error">
      Failed to load terminal: {errString(err)}
    </div>
  {/await}
{:else if pane.thread}
  <!-- Standard chat surface. Companion panes mount through PaneHost. -->
  <div bind:this={chatRoot} data-ui-surface="chat" data-thread-id={pane.thread.id} data-shell-runnable={canRunShell ? '' : undefined} class="relative flex h-full min-h-0 overflow-hidden">
    {@render chatColumnBody()}
    <ConfirmDialog
      open={editResend.confirmOpen}
      title="Revert to this message?"
      description={editResend.confirmDescription}
      confirmLabel="Revert &amp; send"
      destructive={true}
      onConfirm={editResend.confirmPending}
      onCancel={editResend.declinePending}
    />
  </div>
{:else}
  <!-- No thread loaded → no project context. The user picks a project
       + thread from the sidebar (or hits "+" in a project row) to
       proceed. -->
  <div
    bind:this={chatRoot}
    data-ui-surface="chat-empty"
    data-thread-id=""
    data-testid="chat-empty"
    class="pane-placeholder flex h-full w-full items-center justify-center bg-transparent px-8"
  >
    <p class="text-sm text-fg-muted">Select a thread or create a new one to get started.</p>
  </div>
{/if}
