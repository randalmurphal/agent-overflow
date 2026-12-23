<script lang="ts">
  import { threadScopeGrant } from '../../transport/entityScopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import { composerAccess } from './composerAccess';
  // Send + prompt shell. The editing core (textarea, completion menus,
  // attachments, uploads, image placeholders, terminal chips) is
  // ComposerInputSurface.svelte. Workspace pickers live in the chat header.
  //
  // What stays here is what the surface must not decide: whether a send
  // happens and on which thread, thread materialization and empty-draft
  // cleanup, the pending approval / user-input panels, and the activity
  // rail.

  import { onDestroy, onMount, untrack } from 'svelte';
  import { SvelteSet } from 'svelte/reactivity';
  import { paneWorkspacePath, type ThreadPane } from '../../stores/thread.svelte';
  import type { ComposerDraftStore, EmptyThreadCleanup } from '../../stores/composerDraft.svelte';
  import X from '@lucide/svelte/icons/x';
  import Icon from '../primitives/Icon.svelte';
  import IconButton from '../primitives/IconButton.svelte';
  import ComposerInputSurface from './ComposerInputSurface.svelte';
  import type {
    ComposerInputSurfaceHandle,
    ComposerInputValueInfo,
  } from './composerInputSurface';
  import ComposerToolbar from './toolbar/ComposerToolbar.svelte';
  import ActivityRail from './ActivityRail.svelte';
  import { createActivityRailHost } from './activityRailHost.svelte';
  import { activityRailChipClasses, activityRailRowClasses } from './activityRailClasses';
  import ComposerPendingApprovalPanel from './ComposerPendingApprovalPanel.svelte';
  import RenderBoundary from '../shared/RenderBoundary.svelte';
  import StoppingTurn from './StoppingTurn.svelte';
  import AsyncQuestionPicker from './AsyncQuestionPicker.svelte';
  import ComposerPendingUserInputPanel from './ComposerPendingUserInputPanel.svelte';
  import { deriveComposerInputState } from './composerInputState';
  import {
    attachedBackendEntry,
    backendDisplayName,
    threadMachine,
    threadMachineCallable,
    threadMachineUnreachable,
    verifiedThreadMachine,
  } from '../../stores/attachedBackends.svelte';
  import { DictationSession } from '../../dictation/dictationSession.svelte';
  import ComposerDictationCaption from './ComposerDictationCaption.svelte';
  import { browserDictationEnvironment } from '../../dictation/browserDictation';
  import {
    dictationRemote,
    dictationSource,
    refreshDictationSources,
    registerComposerDictation,
  } from '../../stores/dictation.svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { getChatContentWidthPx } from '../../stores/settings.svelte';
  import { chatColumnStyle } from '../chat/chatColumn';
  import { deriveComposerSendState } from './composerSendState';
  import { dispatchSend } from './composerSend';
  import { runInterrupt } from '../../stores/threadInterrupt.svelte';
  import { isAssistantDraftMoved } from '../../stores/assistants.svelte';
  import { applyThreadDeleted, isEmptyDraftCleanupPending, removedOrDeletionObserved, settleEmptyDraftCleanup, withEmptyDraftCleanup } from '../../stores/emptyDraftCleanup';
  import { keepDraftInNewThread } from '../../stores/deletedDraftThread';
  import { ticketLinkPending } from '../../stores/threadTicketLinks.svelte';
  import {
    DeleteEmptyDraftThread,
    GetThreadUserMessageHistory,
    RespondToApproval,
    RespondToUserInput,
    type ApprovalResponse,
    type UserInputResponse,
  } from '../../stores/bindings';
  import { createComposerHistoryRecall, HISTORY_RECALL_LIMIT, recallArrowIntent } from './composerHistoryRecall';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import {
    getPlanComments,
    getThreadCurrentProposedPlan,
    refreshPlanComments,
    refreshThreadProposedPlans,
    retainProposedPlanEventListener,
  } from '../../stores/proposedPlans.svelte';
  import {
    activeDiffReviewSourceForThread,
    getActiveDraftDiffReviewComments,
    refreshDiffReviewComments,
    holdDiffReviewComments,
  } from '../../stores/diffReviewComments.svelte';
  import { addToast } from '../../stores/toast.svelte';
  import { ignoringAlreadyHandled } from '../../transport/alreadyHandled';
  import {
    hasStagedWorktreeIntent,
    isWorktreeIntentApplying,
  } from '../../stores/worktreeIntent.svelte';
  import { prepareThreadWorktreeIntent } from '../../stores/worktreeIntentMaterialize';
  import { providerHasFeature, providerSupports } from '../../providers/catalog';
  import { draftSnapshotMatchesPersistedState } from '../../stores/composerDraftSnapshots';
  import { personPendingMessages, registerQueueItem } from '../../stores/sendQueue.svelte';
  import { buildSendOptions } from '../../utils/sendOptions';
  import { registerComposerDraft } from '../../stores/composerDraftRegistry.svelte';
  import { getThreadById, prependThread } from '../../stores/threads.svelte';
  import { getActiveTurn, getStoppingTurn, isSendInFlight } from '../../stores/threadStatuses.svelte';
  import { isThreadInterruptPending } from '../../stores/threadInterruptState.svelte';
  import { getFocusedPaneId } from '../../stores/panes.svelte';
  import { isPaneOnScreen } from '../../stores/paneLayout.svelte';
  import { getTerminalFocused } from '../../stores/terminalStore.svelte';
  import { errString } from '../../utils/errors';
  import { implementProposedPlan, implementProposedPlanInNewThread } from '../../stores/proposedPlanImplementation';
  import { sourceFromProposedPlanItem } from '../../utils/proposedPlan';
  import { isShellInput, shellCommandFromInput } from '../../utils/shellInvocation';
  import { getShellRun, isShellRunActive, runShellCommand } from '../../stores/shellCommands.svelte';
  import { isTransportClassError } from '../../stores/transportStatus.svelte';
  import { pathBasename } from '../../utils/pathDisplay';
  import type { DiffReviewComment, ProposedPlanComment, SourceDiffReview, SourceProposedPlan, Thread } from '../../types/models';

  interface Props {
    pane: ThreadPane;
    draft: ComposerDraftStore;
    /**
     * Refuse to send while a thread-level operation owns sending: the
     * edit-and-resend saga, which reverts and re-sends under one backend
     * lock. The Send button disables rather than turning into Stop:
     * there is no turn to interrupt, and interrupting would race the
     * saga's own revert. Enter routes through `send()`, so it is gated
     * by the same predicate.
     */
    sendSuspended?: boolean;
  }

  let { pane, draft, sendSuspended = false }: Props = $props();

  let surface: ComposerInputSurfaceHandle | undefined = $state(undefined);
  let composerRoot: HTMLDivElement | undefined = $state(undefined);
  let focusInitialized = false;
  let focusThreadId: string | null = null;
  let emptyDraftCleanupKey: string | null = null;

  const holding = $derived(pane.sendAwaitingConfirmation);
  // Preparation can include creating the thread or its worktree. Keep the
  // submitted draft visible through that wait and the provider confirmation.
  const pendingMessage = $derived.by(() =>
    holding || (preparingSend && hasDraftContent && !shellMode && !routesThroughQueue),
  );

  let isDisabled = $derived(!pane.canCompose || draft.moving);
  // Sending rides `threads:operate`, answering a prompt rides
  // `approvals:respond`, attaching rides `attachments:write`, and running a
  // shell command rides `terminal:operate`. Each control asks for the
  // capability IT needs rather than for a mode: a grant set narrower than
  // full is not necessarily view-only.
  //
  // The controls stay where they are and go inert. A composer that
  // vanished would leave a thread looking broken rather than read-only,
  // and the disabled state is the affordance the rest of the app already
  // uses for a control that is out of reach. `access` below is the one
  // answer every action reads.
  // An agent's question runs in this hidden copy: it is watched and
  // stopped from here, never written to.
  let askCopy = $derived(Boolean(pane.thread?.askCopy));
  // The thread's machine, when it is not this page's own and its socket is
  // down. Empty on a single-backend client and for home, whose drop the
  // transport banner already announces.
  let unreachableTarget = $derived.by(() => {
    const thread = pane.thread;
    if (!thread || !threadMachineUnreachable(thread.id, thread.projectId)) return '';
    const entry = attachedBackendEntry(threadMachine(thread.id, thread.projectId));
    return entry ? backendDisplayName(entry) : 'That computer';
  });
  // `access` is the one answer every action reads (composerAccess.ts): the
  // grant on the thread's computer, `offline` while that computer cannot
  // be called (`threadMachineCallable`). There is deliberately no
  // cross-disconnect send queue (spec, "Pairing and remote-only"), so a
  // composer that stayed live would take a message it cannot deliver.
  // `refused` only when a grant that says so is known.
  let access = $derived(composerAccess(
    !pane.thread || threadMachineCallable(pane.thread.id, pane.thread.projectId),
    (scope) => threadScopeGrant(scope, pane.threadId, pane.thread?.projectId),
  ));
  let compactLayout = $derived(isCompactLayout());
  let columnStyle = $derived(chatColumnStyle('composer', getChatContentWidthPx(), compactLayout));

  // Dictation records here and transcribes on the computer the thread runs
  // on. A session belongs to one thread on one computer: switching either
  // abandons a recording rather than landing its words in another thread.
  // A thread whose computer is not verified has no mic and asks no computer.
  let dictationMachine = $derived(verifiedThreadMachine(pane.threadId ?? ''));
  let dictation = $state<DictationSession | null>(null);
  // What this engine can capture, fixed for the page's life.
  const dictationEngine = {
    records: browserDictationEnvironment.format() !== null,
    streamsPcm: browserDictationEnvironment.streamsPcm(),
  };
  $effect(() => {
    if (dictationMachine !== null) void refreshDictationSources(dictationMachine);
  });
  $effect(() => {
    const backend = dictationMachine;
    void pane.threadId;
    if (backend === null) {
      dictation = null;
      return;
    }
    const session = new DictationSession(browserDictationEnvironment, dictationRemote(backend, dictationEngine), (text) =>
      surface?.insertText(text) ?? false,
    );
    dictation = session;
    const release = registerComposerDictation(pane.paneId, backend, session, () => showDictation);
    return () => {
      release();
      session.dispose();
    };
  });
  // An engine that cannot capture for any source the computer has on shows
  // no mic rather than one that fails.
  let showDictation = $derived(
    !isDisabled && !pendingMessage && access.send === 'granted' && !askCopy && dictationMachine !== null
      && dictationSource(dictationMachine, dictationEngine) !== null,
  );
  // Hiding the mic mid-recording (a sign-out, a lost grant) abandons the
  // recording, so no microphone stays open behind a control that is gone.
  // So does losing the source the recording started with, even when the
  // other source is still on: switching live off stops the stream.
  $effect(() => {
    const session = dictation;
    if (!session) return;
    const source = showDictation && dictationMachine !== null ? dictationSource(dictationMachine, dictationEngine) : null;
    const active = session.activeSource;
    if (active !== null && active !== source) untrack(() => session.cancel());
  });

  // Mid-round signal: a wire round is currently in flight (the model
  // is streaming text/tool work). The composer stays typeable during
  // a round and Send routes through the backend-owned per-thread
  // queue (RegisterQueueItem), and the backend dispatch worker delivers
  // each queued message via Send/Steer as soon as possible.
  //
  // BETWEEN rounds (the model's message ended while a local_agent still
  // runs and the CLI withholds its result) `getActiveTurn` returns null
  // and `isTurnActive` is false, so the composer dispatches directly.
  // The next round (a wake, a continuation or the user's new prompt)
  // re-flips this on. See docs/architecture/turn-lifecycle.md § Rounds
  // and turns.
  let stoppingTurn = $derived(pane.threadId ? getStoppingTurn(pane.threadId) : null);
  let isTurnActive = $derived(getActiveTurn(pane.threadId) !== null);
  // A stopped turn stays open until its provider settles it. The backend
  // queues a send until then, so the plan actions, which need an idle
  // thread, wait for the same signal.
  let isTurnOpen = $derived(isTurnActive || stoppingTurn !== null);
  // Send routes through the queue on the wire signal above and on one
  // presentation signal: the pane's reveal frontier is still up (a
  // completed turn's text is still draining). A direct send's row lands
  // after that frontier, and `sliceRevealedNodes` withholds it with
  // everything else past the frontier, so the person's own message would
  // leave the composer and appear nowhere until the drain ended. The
  // queue path's preview is the home for a message accepted but not yet
  // renderable, and the hand-off lands the row when the gate releases it.
  // The backend dispatches an accepted message at once when nothing is
  // running, so the provider sees the same send either way.
  let routesThroughQueue = $derived(isTurnOpen || pane.revealBoundary !== null);
  let interruptPending = $derived(isThreadInterruptPending(pane.threadId));
  let blockingApprovals = $derived(pane.pendingApprovals);
  let activeApproval = $derived(blockingApprovals[0]);
  let activeUserInput = $derived(pane.pendingUserInputs[0]);
  let hasBlockingPrompt = $derived(Boolean(activeApproval));
  let hasUserInputPrompt = $derived(!hasBlockingPrompt && Boolean(activeUserInput));
  let hasInteractivePrompt = $derived(hasBlockingPrompt || hasUserInputPrompt);

  const activityRail = createActivityRailHost(() => pane, () => hasUserInputPrompt);
  let releaseActivityRail: (() => void) | null = null;
  let railVisible = $derived(activityRail.railVisible);
  let userInputPanel: ReturnType<typeof ComposerPendingUserInputPanel> | undefined = $state(undefined);
  // The answer typed into the open prompt. A new prompt (the panel's
  // `{#key}`) starts empty; a refreshed copy of the same prompt keeps it.
  let userInputKey = $derived(activeUserInput ? promptKey(activeUserInput) : '');
  let userInputCustomAnswer = $derived.by(() => (void userInputKey, ''));
  // Collapse state for the pending-user-input popup lives on the pane (via
  // liveTodoState), per-thread sticky exactly like the todos/background
  // toggles: it survives thread switches and is inherited by the next input
  // request in the same thread. Collapse is visual only; the popup stays
  // mounted so entered answers survive collapse/expand.
  let userInputCollapsed = $derived(pane.activityRailInputCollapsed);
  let sending = $state(false);
  let preparingSend = $state(false);
  let sendAdmission: symbol | null = null;
  let cancelStaleSend = $state<(() => void) | null>(null);
  let disposed = false;
  let preparingWorktree = $state(false);
  let releasePlanEvents: (() => void) | null = null;
  // Plans implemented from this composer, until it shows another thread or draft.
  const locallyImplementedPlanIds = $derived.by(() => (void pane.threadId, void pane.hasDraftPlaceholder, new SvelteSet<string>()));
  let hasDraftContent = $derived(
    draft.content.trim().length > 0 ||
      draft.attachments.length > 0 ||
      draft.terminalChips.length > 0,
  );
  let latestPlanItem = $derived.by(() => getThreadCurrentProposedPlan(pane.threadId));
  let latestPlanSource = $derived.by<SourceProposedPlan | null>(() => {
    if (latestPlanItem?.id && locallyImplementedPlanIds.has(latestPlanItem.id)) return null;
    return sourceFromProposedPlanItem(pane.threadId, latestPlanItem);
  });
  // Comments live in the per-(threadId, planItemId) store cache so the
  // Composer's "Send N comments" / "Implement" / "Refine" label and the
  // PlanSidebar's footer Send button observe the same source after CRUD or
  // a sendDrafts call.
  let latestPlanDraftComments: ProposedPlanComment[] = $derived(
    latestPlanSource
      ? getPlanComments(latestPlanSource.threadId, latestPlanSource.itemId).filter((c) => c.status === 'draft')
      : [],
  );
  let hasDraftPlanComments = $derived(latestPlanSource !== null && latestPlanDraftComments.length > 0);
  let activeDiffReviewSource: SourceDiffReview | null = $derived(activeDiffReviewSourceForThread(pane.threadId));
  let activeDiffReviewDraftComments: DiffReviewComment[] = $derived(
    activeDiffReviewSource
      ? [...getActiveDraftDiffReviewComments(pane.threadId)]
      : [],
  );
  let hasDraftDiffReviewComments = $derived(Boolean(activeDiffReviewSource) && activeDiffReviewDraftComments.length > 0);
  // Shell mode: a draft whose first character is `!` runs as a command in the
  // thread's workspace and its output is sent. A draft that already holds a
  // command's output (a message taken back) is a message again, so restoring
  // one and pressing Enter resends it instead of running the command twice.
  let shellMode = $derived(
    !hasInteractivePrompt
      && isShellInput(draft.content)
      && !draft.attachments.some((attachment) => attachment.shell),
  );
  let shellCommand = $derived(shellMode ? shellCommandFromInput(draft.content) : null);
  let shellRunning = $derived(isShellRunActive(pane.threadId));
  let shellBlockedReason = $derived(
    !shellMode ? ''
      : access.shell === 'refused' ? 'This session cannot run commands'
      : grantBlockedTitle(access.shell) ?? (shellRunning ? 'A command is already running' : ''),
  );
  let shellSendState = $derived<'ready' | 'empty' | 'blocked' | undefined>(
    !shellMode ? undefined
      : shellBlockedReason ? 'blocked'
      : shellCommand === null ? 'empty'
      : 'ready',
  );
  let sendState = $derived(deriveComposerSendState({
    shell: shellSendState,
    isDisabled,
    sendAccess: access.send,
    askCopy,
    sending: false,
    sendSuspended: sendSuspended || interruptPending || holding,
    hasBlockingPrompt,
    hasUserInputPrompt,
    hasDraftContent,
    hasPlanSource: Boolean(latestPlanSource),
    hasDraftPlanComments,
    hasDiffReviewSource: Boolean(activeDiffReviewSource),
    hasDraftDiffReviewComments,
    isTurnActive,
    isTurnStopping: stoppingTurn !== null,
  }));
  let canSend = $derived(sendState.canSend && !sending);
  let sendLabel = $derived(sendState.label);
  let sendAction = $derived(sendState.action);
  let hasPlanImplementAction = $derived(sendState.hasPlanImplementAction);
  let inputState = $derived(deriveComposerInputState({
    isDisabled,
    sendAccess: access.send,
    askCopy,
    unreachableTarget,
    compact: compactLayout,
    hasBlockingPrompt,
    hasUserInputPrompt,
    userInputCustomAnswer,
    draftContent: draft.content,
    hasDiffReviewSource: Boolean(activeDiffReviewSource),
    hasDraftDiffReviewComments,
    hasPlanSource: Boolean(latestPlanSource),
    hasDraftPlanComments,
  }));
  let inputDisabled = $derived(inputState.disabled);
  let inputValue = $derived(inputState.value);
  let placeholder = $derived(inputState.placeholder);

  function draftHasContentOrSourceNow(): boolean {
    return (
      draft.content.trim().length > 0 ||
      draft.attachments.length > 0 ||
      draft.terminalChips.length > 0 ||
      draft.sourceProposedPlan !== null
    );
  }

  function emptyDraftCleanupHasActiveWork(): boolean {
    return (
      draft.hydrating ||
      draft.moving ||
      draft.hasPendingSave ||
      sending ||
      pane.sendInFlight ||
      isTurnActive ||
      (surface?.uploading() ?? false) ||
      // A workspace choice is draft content. New-worktree intent protects the
      // row before the checkout exists; worktreePath protects it after the
      // thread-scoped move clears that intent, including across restarts.
      hasStagedWorktreeIntent(pane.thread) ||
      Boolean(pane.thread?.worktreePath) ||
      // A ticket link keeps the thread too (store threadRealClause). Linking
      // a New thread materializes it before the link lands; deleting it then
      // fails the link.
      Boolean(pane.thread?.ticketLink) ||
      ticketLinkPending(pane.paneId) ||
      // Applying a staged branch/worktree intent materializes an item-less
      // draft row first; deleting it mid-RPC fails the apply on the backend.
      isWorktreeIntentApplying(pane.threadId) ||
      // Running a command clears the composer while the thread is still
      // empty. Its output becomes the first message, and a failure notice
      // has to stay readable.
      getShellRun(pane.threadId) !== null
    );
  }

  // While the emptied draft's delete is in flight, uploads and sends (and
  // the toolbar's row writers, stores/emptyDraftCleanup.ts) wait for it, then
  // use the thread the pane shows: the kept thread, or the replacement that
  // carries what was typed.
  function threadIdForUpload(): string | null {
    const threadId = pane.threadId;
    if (isEmptyDraftCleanupPending(threadId)) return null;
    return threadId;
  }

  async function ensureThreadIdForUpload(): Promise<string | null> {
    if (isEmptyDraftCleanupPending(pane.threadId)) await settleEmptyDraftCleanup(pane.threadId);
    return pane.ensureMaterializedThread();
  }

  async function handleEmptyDraftCleanupResult(
    cleanupDraft: ComposerDraftStore,
    threadId: string,
    settings: Thread,
    deleted: boolean,
    answer: EmptyThreadCleanup | null,
  ): Promise<void> {
    // Also reached when only the deletion broadcast proved the delete.
    const unsaved = (deleted ? cleanupDraft.releaseDeletedThread(threadId) : null)
      ?? (answer && 'unsaved' in answer ? answer.unsaved : null);
    // Unknown is treated as contested: the store already moved the text off
    // the thread and reported why.
    const yielded = !deleted && (answer?.outcome === 'contested' || answer?.outcome === 'unknown');
    if (pane.threadId !== threadId) {
      // Typed into the thread, then moved on: the text is kept in a new
      // draft thread, as a new thread left with text in it is.
      if (unsaved) await keepDraftInNewThread(settings, unsaved, cleanupDraft);
      return;
    }
    if (yielded) {
      // Another screen's draft kept the thread. It stays theirs, listed;
      // what this screen typed meanwhile goes to a new thread. A thread
      // whose state is unknown is left to the backend's row frames.
      emptyDraftCleanupKey = null;
      if (pane.dematerializeEmptyDraftThread()) {
        const replacementId = await pane.ensureMaterializedThread();
        if (replacementId) resetTextareaHeight();
      }
      return;
    }
    if (emptyDraftCleanupHasActiveWork() || draftHasContentOrSourceNow()) {
      emptyDraftCleanupKey = null;
      if (deleted && pane.dematerializeEmptyDraftThread()) {
        const replacementId = await pane.ensureMaterializedThread();
        if (replacementId) resetTextareaHeight();
      }
      return;
    }
    if (!deleted) return;
    if (pane.dematerializeEmptyDraftThread()) {
      await draft.setThread(null);
      resetTextareaHeight();
    }
  }

  // $derived cutoffs for the cleanup effect below: `pane.thread` is replaced
  // wholesale on every row sync and `pane.items` on every streaming flush, so
  // reading either directly would wake the effect many times per second
  // mid-turn even though its answers never moved.
  const isDraftThread = $derived(pane.thread?.isDraft === true);
  const timelineEmpty = $derived(pane.items.length === 0);

  // Delete an empty materialized draft after its empty state has been saved.
  // Materialization still happens for first real content, uploads, and sends;
  // this trims the row back to a placeholder when that content is fully erased.
  $effect(() => {
    const threadId = pane.threadId;
    if (!threadId || draft.threadId !== threadId || draft.hydrating) return;
    if (!draft.ownsEmptyThreadCleanup) return;
    if (pane.hasDraftPlaceholder || emptyDraftCleanupHasActiveWork()) return;
    if (!isDraftThread) return;
    if (!timelineEmpty) return;
    const draftHasContentOrSource = hasDraftContent || draft.sourceProposedPlan !== null;
    const hasPendingSave = draft.hasPendingSave;
    untrack(() => {
      if (draftHasContentOrSource) {
        emptyDraftCleanupKey = null;
        // Until cleanup settles, new text may belong to a different row.
        if (pane.thread && !isEmptyDraftCleanupPending(threadId) && !getThreadById(threadId)) {
          prependThread(pane.thread);
        }
        return;
      }
      if (hasPendingSave) return;
      if (emptyDraftCleanupKey === threadId) return;
      const settings = pane.thread;
      if (!settings) return;
      emptyDraftCleanupKey = threadId;
      // The draft store orders the delete with this thread's saves, so text
      // typed while it is in flight is never saved to a deleted thread.
      const cleanupDraft = draft;
      let answer: EmptyThreadCleanup | null = null;
      void (async () => {
        try {
          await withEmptyDraftCleanup(
            threadId,
            async () => {
              answer = await cleanupDraft.deleteEmptyThread(
                threadId,
                () => removedOrDeletionObserved(threadId, () => DeleteEmptyDraftThread(threadId)),
              );
              return answer.outcome === 'deleted';
            },
            (deleted) => handleEmptyDraftCleanupResult(cleanupDraft, threadId, settings, deleted, answer),
          );
        } catch (err) {
          emptyDraftCleanupKey = null;
          pane.setGeneralError(`Failed to clean up empty draft thread: ${errString(err)}`, err);
        }
      })();
    });
  });

  // Initial focus per thread entry. ChatView stays mounted across
  // placeholder materialization so the same draft store can finish the
  // user's first send/upload; reset focus initialization explicitly when
  // the active backend thread changes.
  // `focusInputAtEnd` reads off the live DOM so the same code
  // covers the regular composer (bound to draft.content) and the
  // user-input-prompt case (bound to userInputCustomAnswer).
  $effect(() => {
    const inputMounted = surface?.inputMounted() ?? false;
    const hydrating = draft.hydrating;
    const draftThreadId = draft.threadId;
    const expectedThreadId = pane.threadId;
    if (focusThreadId !== expectedThreadId) {
      focusThreadId = expectedThreadId;
      focusInitialized = false;
    }
    if (focusInitialized) return;
    if (!inputMounted) return;
    if (draftThreadId !== expectedThreadId) return;
    if (hydrating) return;
    focusInitialized = true;
    // Don't yank focus away from a terminal in THIS pane that already owns it.
    // Opening the bottom terminal re-arms this initial-focus pass; by the time
    // the draft re-hydrates the xterm may already hold DOM focus, and focusing
    // the composer here would steal it back (the reported cold-open regression).
    // Consuming the one-shot above means a later terminal blur won't trigger a
    // delayed re-steal. Scoped to `pane.paneId` so a focused terminal in a
    // different pane never blocks this composer's initial focus.
    // `getTerminalFocused` reads a plain module map, not reactive state, so
    // this adds no dependency; it's a point-in-time check at the moment focus
    // would otherwise move.
    if (getTerminalFocused(pane.paneId)) return;
    // Only the composer of the pane that holds LOGICAL focus may take DOM
    // focus on thread entry: startup restore and a global-surface close
    // run this pass in EVERY pane, and a background grab scrolls the strip
    // and re-fires focusin into focusPane. Raw focus id on purpose: when a
    // companion pane is focused, focusing its source's composer would fire
    // focusin on the source section and demote the companion. Untracked
    // point-in-time check like the terminal guard above; the one-shot is
    // already consumed, so later focus changes must not re-arm it.
    if (untrack(getFocusedPaneId) !== pane.paneId) return;
    // Never on the phone. Focus there raises the keyboard over the
    // transcript the reader just opened the thread to see; the keyboard
    // comes up when they tap the input. The
    // one-shot is already consumed, so a later layout flip cannot re-arm
    // it. Untracked for the same reason as the guards above.
    if (untrack(isCompactLayout)) return;
    surface?.focusInputAtEnd();
  });

  $effect(() => {
    const threadId = pane.threadId;
    untrack(() => { void refreshThreadProposedPlans(threadId); });
  });

  // A new plan item (an edit replaces it) is a new source: read its comments again.
  $effect(() => {
    const source = latestPlanSource;
    if (!source?.threadId || !source.itemId) return;
    untrack(() => { void refreshPlanComments(source.threadId, source.itemId); });
  });

  $effect(() => {
    const source = activeDiffReviewSource;
    if (!source?.threadId || !source.scope) return;
    untrack(() => {
      void refreshDiffReviewComments(source.threadId!, source.scope, source.sourceKey).catch((err) => {
        console.warn('Failed to refresh diff review comments:', err);
      });
    });
    // The drafts a send carries stay cached while this composer offers them.
    return holdDiffReviewComments(source.threadId, source.scope, source.sourceKey);
  });

  /**
   * Apply + bind the pane's staged branch/worktree choice. Returns false
   * when the workspace could not be produced: the send must not continue,
   * and the draft is still untouched at this point, so the user keeps
   * everything they typed.
   */
  async function prepareWorktreeForSend(pane: ThreadPane, isCurrent: () => boolean): Promise<boolean> {
    try {
      await prepareThreadWorktreeIntent({
        pane,
        onWorktreePrepareStarted: () => {
          if (isCurrent()) preparingWorktree = true;
        },
        onWorktreePrepareFinished: () => {
          if (isCurrent()) preparingWorktree = false;
        },
      });
      return true;
    } catch (err) {
      console.error('Failed to prepare the thread workspace:', err);
      if (isCurrent()) pane.setGeneralError(`Failed to prepare the workspace: ${errString(err)}`, err);
      return false;
    } finally {
      if (isCurrent()) preparingWorktree = false;
    }
  }

  $effect(() => {
    cancelStaleSend?.();
  });

  async function send(includeReviewComments = true) {
    if (sending || !sendState.canSend) return;
    const owner = Symbol();
    sendAdmission = owner;
    sending = true;
    preparingSend = true;
    const release = () => {
      if (sendAdmission !== owner) return;
      sendAdmission = null;
      cancelStaleSend = null;
      sending = false;
      preparingSend = false;
      preparingWorktree = false;
    };
    try {
      // A send pressed while the emptied draft's delete is in flight belongs
      // to the thread the composer shows once that settles. Guarded so an
      // ordinary send keeps its synchronous path to the draft clear.
      if (isEmptyDraftCleanupPending(pane.threadId)) {
        await settleEmptyDraftCleanup(pane.threadId);
        if (disposed || sendAdmission !== owner || !sendState.canSend) return;
      }
      const sendPane = pane;
      const sendDraft = draft;
      const contextKey = draft.contextKey;
      const initialThreadId = pane.threadId;
      const placeholderId = pane.draftPlaceholder?.id;
      const isCurrent = () => !disposed && sendAdmission === owner && pane === sendPane && draft === sendDraft
        && draft.contextKey === contextKey
        && (initialThreadId === null || pane.threadId === initialThreadId)
        && (!pane.hasDraftPlaceholder || pane.draftPlaceholder?.id === placeholderId)
        && pane.threadId === draft.threadId;
      cancelStaleSend = () => { if (!isCurrent()) release(); };
      await sendAdmitted(sendPane, sendDraft, includeReviewComments, isCurrent, release);
    } finally {
      release();
    }
  }

  async function sendAdmitted(
    pane: ThreadPane,
    draft: ComposerDraftStore,
    includeReviewComments: boolean,
    isCurrent: () => boolean,
    release: () => void,
  ) {
    // Intercepted commands (`/model`, `/clear`, `/compact`, …) are decided
    // from the text alone and BEFORE anything else the send path does: they
    // must not materialize a thread, open a queue slot, or leave a persisted
    // draft behind. The composed message is what the backend would have seen,
    // so the classification matches what a send would actually have sent.
    // The command Enter was pressed on. The steps below await, and the text
    // can change under them; only this command may run.
    const commandAtSubmit = shellCommand;
    if (!hasUserInputPrompt && (surface?.consumeInterceptedSend(draft.composeOutgoingMessage()) ?? false)) {
      // Consume the TEXT only. Attachments and terminal chips are the user's
      // uploads, not part of the command, so they stay in the draft.
      draft.setContent('');
      resetSubmittedInput();
      return;
    }
    // Dropping a file and pressing Enter is ONE gesture. Every branch below
    // snapshots `draft.attachments`, and an upload still in the air is not in
    // it yet, so the message would go without the attachment the user just
    // added. Awaited here, above the branch point, so the queue path and the
    // send path cannot answer this differently. Admission is already held,
    // so repeated clicks cannot resume against the first send's cleared draft.
    //
    // Guarded rather than awaited unconditionally: an already-resolved promise
    // still costs the rest of `send` a microtask hop, and the overwhelmingly
    // common send has no upload to wait for.
    if (surface?.uploading()) await surface.waitForUploads();
    if (!isCurrent() || !sendState.canSend) return;
    if (!pane.threadId) {
      if (!(await pane.ensureMaterializedThread()) || !isCurrent() || !sendState.canSend) return;
    }
    // Materialize first. Workspace choices are row-owned, and materializing
    // also seeds the default-worktree setting. Existing threads stay on the
    // synchronous path until a staged choice actually needs an RPC.
    if (hasStagedWorktreeIntent(pane.thread)) {
      if (!(await prepareWorktreeForSend(pane, isCurrent)) || !isCurrent() || !sendState.canSend) return;
    }
    if (shellMode || commandAtSubmit !== null) {
      // After the awaits above, so the command runs in the workspace they
      // settled. Text edited meanwhile is left alone, unsent and not run.
      const shellThreadId = pane.threadId;
      if (commandAtSubmit === null || shellCommand !== commandAtSubmit || !shellThreadId) return;
      await runShellFromComposer(pane, draft, shellThreadId, commandAtSubmit);
      return;
    }
    const planSourceForImplement = latestPlanSource;
    if (planSourceForImplement && !hasDraftContent && !hasDraftPlanComments && !hasDraftDiffReviewComments) {
      preparingSend = false;
      try {
        const implemented = await implementProposedPlan(
          pane,
          planSourceForImplement,
          {
            onWorktreePrepareStarted: () => {
              if (isCurrent()) preparingWorktree = true;
            },
            onWorktreePrepareFinished: () => {
              if (isCurrent()) preparingWorktree = false;
            },
          },
        );
        if (implemented && isCurrent()) {
          locallyImplementedPlanIds.add(planSourceForImplement.itemId);
        }
      } finally {
        if (isCurrent()) preparingWorktree = false;
      }
      return;
    }

    const sourceForSend = latestPlanSource;
    const hasDraftContentForSend = hasDraftContent;
    const composedMessage = draft.composeOutgoingMessage();
    const commentsForSend = sourceForSend && includeReviewComments && !hasDraftDiffReviewComments
      ? latestPlanDraftComments
      : [];
    const diffReviewSourceForSend = includeReviewComments && activeDiffReviewDraftComments.length > 0
      ? activeDiffReviewSource
      : null;
    const diffReviewCommentsForSend = diffReviewSourceForSend
      ? activeDiffReviewDraftComments
      : [];
    const message = hasDraftContentForSend ? composedMessage : '';
    // Drafts seeded by "Implement plan in new thread" carry a persisted
    // sourceProposedPlan ref. buildSendOptions resolves revision-vs-source
    // precedence for both the direct and queued paths.
    const draftSourcePlan = draft.sourceProposedPlan ?? null;

    const snapshot = {
      content: draft.content,
      attachments: draft.attachments.slice(),
      terminalChips: draft.terminalChips.slice(),
      sourceProposedPlan: draftSourcePlan,
    };
    // Capture once before either path awaits. The raw draft is independent
    // of expanded message text and the source-vs-revision send options.
    const sendOptions = buildSendOptions({
      attachmentIds: snapshot.attachments.map((attachment) => attachment.id),
      consumeDraft: snapshot,
      sourceProposedPlan: draftSourcePlan ?? undefined,
      revisionSourceProposedPlan: sourceForSend && (hasDraftContentForSend || commentsForSend.length > 0)
        ? sourceForSend
        : undefined,
      revisionSourceCommentIds: commentsForSend.length > 0 ? commentsForSend.map((comment) => comment.id) : undefined,
      revisionSourceDiffReview: diffReviewSourceForSend ?? undefined,
      revisionSourceDiffCommentIds: diffReviewCommentsForSend.length > 0
        ? diffReviewCommentsForSend.map((comment) => comment.id)
        : undefined,
    });

    // Mid-round path: backend owns the queue. Both providers go
    // through the same `RegisterQueueItem` RPC; the backend keeps the
    // pending preview alive until the provider echo creates the chat row.
    // The Composer is intentionally provider-agnostic here: the unified
    // backend queue decides between steering and queueing.
    if (routesThroughQueue) {
      const midTurnThreadId = pane.threadId;
      if (!midTurnThreadId) return;
      const draftReady = draft.prepareForSend();
      draft.clearLocalForSend();
      resetSubmittedInput();
      try {
        // Show the pending submission during draft preparation and RPC
        // admission too. Release typing admission once preparation succeeds.
        await registerQueueItem(midTurnThreadId, message, sendOptions, draftReady.then(release));
      } catch (err) {
        // A handoff moved this text to the assistant's new thread's
        // composer; restoring it here as well would leave it in two.
        if (isAssistantDraftMoved(err)) {
          addToast('info', err.message);
          return;
        }
        pane.setGeneralError(`Failed to queue message: ${String(err)}`, err);
        // Putting the message back is a second, independent operation: if
        // it fails too, the banner has to say so rather than let the queue
        // failure imply the text is safe in the composer.
        try {
          await draft.restoreUnsentDraftFor(midTurnThreadId, snapshot);
        } catch (restoreErr) {
          console.error('Failed to restore the draft after a failed queue:', restoreErr);
          pane.setGeneralError(
            `Failed to queue message, and the draft could not be restored: ${String(err)}`,
            err,
          );
        }
        return;
      }
      return;
    }

    const threadId = pane.threadId;
    if (!threadId) return;
    preparingSend = false;
    pane.setSendInFlight(true);
    const draftReady = draft.prepareForSend();

    // The pane this send belongs to, captured alongside `threadId`: the
    // settle below runs after an await, and the pane binding can have
    // moved by then.
    const sendPane = pane;
    sendPane.awaitSendConfirmation(sendOptions.sendId, () => {
      if (draft.threadId === threadId && draftSnapshotMatchesPersistedState(draft.snapshot(), snapshot)) {
        draft.clearLocalForSend();
        resetSubmittedInput();
      }
    });

    try {
      const consume = await dispatchSend({
        draftReady,
        threadId,
        message,
        options: sendOptions,
        snapshot,
        restoreDraft: async (tid, snap) => {
          if (draft.hasPendingSave || draft.threadId !== tid || !draftSnapshotMatchesPersistedState(draft.snapshot(), snapshot)) {
            await draft.restoreUnsentDraftFor(tid, snap);
          }
        },
        draftThreadId: () => draft.threadId,
        reportError: (msg, err) => sendPane.setGeneralError(msg, err),
      });
      if (consume) sendPane.confirmSend(threadId, sendOptions.sendId);
      else sendPane.cancelSendConfirmation(sendOptions.sendId);
      if (diffReviewSourceForSend) {
        await refreshDiffReviewComments(threadId, diffReviewSourceForSend.scope, diffReviewSourceForSend.sourceKey);
      }
    } finally {
      if (isCurrent()) {
        preparingWorktree = false;
        sendPane.setSendInFlight(false);
      }
    }
  }

  /**
   * Runs a `!command`. Only the text is consumed: attachments and terminal
   * chips are not part of a command and stay for the next message. The run
   * shows above the composer (ShellRunCard) and its output is sent by the
   * backend when it exits, so nothing is added to the timeline here.
   */
  async function runShellFromComposer(
    pane: ThreadPane,
    draft: ComposerDraftStore,
    threadId: string,
    command: string,
  ): Promise<void> {
    const typed = draft.content;
    draft.setContent('');
    resetSubmittedInput();
    try {
      await runShellCommand(threadId, command);
    } catch (err) {
      // A lost reply is not a refusal. The store keeps the run's identity,
      // so running the restored text again cannot start it twice.
      const message = isTransportClassError(err)
        ? 'The connection dropped while the command was starting. Run it again: a command that already started is not run twice.'
        : `Failed to run the command: ${errString(err)}`;
      pane.setGeneralError(message, err);
      // The text goes back ahead of anything typed since, on the thread it
      // was typed in even when the pane has moved on.
      try {
        await draft.restoreUnsentDraftFor(threadId, { content: typed, attachments: [], terminalChips: [] });
      } catch (restoreErr) {
        console.error('Failed to restore the command text:', restoreErr);
        pane.setGeneralError(`${message} The command text could not be restored.`, err);
      }
    }
  }

  async function sendPlanToNewThread() {
    if (!latestPlanSource || sending || isTurnOpen || access.send !== 'granted') return;
    sending = true;
    try {
      await implementProposedPlanInNewThread(pane, latestPlanSource, {
        onWorktreePrepareStarted: () => {
          preparingWorktree = true;
        },
        onWorktreePrepareFinished: () => {
          preparingWorktree = false;
        },
      });
    } finally {
      preparingWorktree = false;
      sending = false;
    }
  }

  function interrupt() {
    // The Stop owns the working presentation: it clears it in this tick or,
    // when a background agent would die with the turn, after the person
    // confirms (stores/threadInterrupt.svelte.ts).
    if (access.send !== 'granted') return;
    runInterrupt(pane);
  }

  // The tap must reach Send before blur can resize the viewport. Only
  // dismiss when the draft is consumed, never on a refused send or Stop.
  function resetSubmittedInput() {
    if (compactLayout) surface?.blurInput();
    resetTextareaHeight();
    surface?.recreateInput();
  }

  function resetTextareaHeight() {
    surface?.resetInputHeight();
  }

  /**
   * The composer's first look at a composer-textarea keydown, before the
   * completion menus see it. ArrowUp with a user-input request open walks
   * into its option list, rendered above the input surface, so only this
   * component can find it.
   */
  function claimKeydown(e: KeyboardEvent): boolean {
    if (e.key === 'Escape' && dictation && dictation.phase !== 'idle') {
      e.preventDefault();
      dictation.cancel();
      return true;
    }
    if (hasUserInputPrompt && e.key === 'ArrowUp' && !e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey) {
      const optionButtons = composerRoot?.querySelectorAll<HTMLButtonElement>('[data-user-input-option]');
      const lastOption = optionButtons?.[optionButtons.length - 1];
      if (lastOption) {
        e.preventDefault();
        // preventScroll, matching the panel's own focusOption: DOM focus
        // must never scroll the pane strip (see paneComposerFocus.ts).
        lastOption.focus({ preventScroll: true });
        return true;
      }
    }
    return false;
  }

  // ---- ArrowUp history recall ----
  //
  // Session semantics, persistence contract, and the merge of backend
  // history + loaded window + pending sends live in
  // composerHistoryRecall.ts. What stays here is the caret gate and the
  // paint: recall only fires from the textarea's very first / very last
  // position, so the native "ArrowUp jumps to the start of the first
  // line" (and its inverse) keeps working everywhere else.
  const historyRecall = createComposerHistoryRecall({
    threadId: () => pane.threadId,
    draftContent: () => draft.content,
    draftHasPendingSave: () => draft.hasPendingSave,
    draftHasAttachments: () => draft.attachments.length > 0 || draft.terminalChips.length > 0,
    flushDraft: () => draft.flushPending(),
    fetchHistory: (threadId) => GetThreadUserMessageHistory(threadId, HISTORY_RECALL_LIMIT),
    paneItems: () => pane.items,
    pendingMessages: () => personPendingMessages(pane.threadId),
    paint: paintHistoryPreview,
    reportError: (msg, err) => pane.setGeneralError(msg, err),
  });

  function paintHistoryPreview(text: string, caret: 'start' | 'end'): void {
    draft.applyHistoryPreview(text);
    // The textarea is controlled, so the DOM value lands on Svelte's
    // flush; caret + autosize read the live DOM and must run after it
    // (same microtask idiom as the pending-panel restore below). The
    // caret parks at the walk's leading edge (offset 0 going up, the
    // end going down), so repeating the same arrow keeps walking.
    queueMicrotask(() => {
      if (caret === 'start') surface?.focusInputAtStart();
      else surface?.focusInputAtEnd();
      surface?.autosizeInput();
    });
  }

  function claimHistoryRecallKey(e: KeyboardEvent): boolean {
    if (hasUserInputPrompt) return false;
    // Mid-IME-composition the arrows walk the candidate list.
    if (isImeComposingEvent(e)) return false;
    const node = e.target instanceof HTMLTextAreaElement ? e.target : null;
    if (!node) return false;
    const intent = recallArrowIntent(e, {
      start: node.selectionStart,
      end: node.selectionEnd,
      valueLength: node.value.length,
    });
    if (!intent) return false;
    const claimed = intent === 'up' ? historyRecall.arrowUp() : historyRecall.arrowDown();
    if (claimed) e.preventDefault();
    return claimed;
  }

  function submitFromEnter(): void {
    if (hasUserInputPrompt) {
      void userInputPanel?.advanceOrSubmit();
      return;
    }
    if (hasBlockingPrompt) return;
    // Mid-turn Enter routes through send() like a click; send() picks
    // the enqueue path when `routesThroughQueue` is true. No mid-turn
    // keyboard block: it would diverge from both reference UIs and
    // from the click-to-queue affordance below.
    void send();
  }

  function handleInputValue(value: string, { appliedToDraft }: ComposerInputValueInfo) {
    if (hasUserInputPrompt) {
      userInputCustomAnswer = value;
      return;
    }
    if (!appliedToDraft) {
      draft.setContent(value);
    }
    if (pane.hasDraftPlaceholder && value.trim().length > 0) {
      void pane.ensureMaterializedThread();
    }
  }

  function blockPromptAttachment(event: Event, notify = true): boolean {
    if (!hasInteractivePrompt) return false;
    event.preventDefault();
    if (notify) {
      addToast('warning', 'Answer the pending prompt before attaching files');
    }
    return true;
  }

  // If a provider opts out of composer attachments, this fronts the prompt guard
  // so the four add-paths (paste + three drag events) refuse the event before any
  // upload state machinery runs, which also keeps the drag-active hint from
  // appearing, since handleDragEnter bails first. No current provider sets
  // attachments:false (claude-tui ingests pasted images by injecting the file
  // path into the real TUI composer), so this only guards a future opt-out.
  let supportsAttachments = $derived(providerSupports(pane.thread?.provider, 'attachments'));

  function blockAttachment(event: Event, notify = true): boolean {
    // Uploading rides `attachments:write` on a computer this page can
    // reach, and a paste or a drop is not a control anybody chose to press,
    // so this refuses without a toast. Nothing was offered, so nothing
    // failed.
    if (access.attach !== 'granted') {
      event.preventDefault();
      return true;
    }
    if (!supportsAttachments) {
      event.preventDefault();
      if (notify) {
        addToast('warning', 'This provider doesn’t support attachments');
      }
      return true;
    }
    return blockPromptAttachment(event, notify);
  }

  // Another screen showing this same thread may have answered the prompt
  // first. That is not a failure to report (the question is closed, just not
  // by this click), so it resolves quietly and the panel closes on the
  // resolution event like any other.
  // A prompt asked again under the same request id is another prompt: its
  // panel starts fresh rather than carry the earlier one's answers.
  function promptKey(prompt: { requestId: string; occurrence?: string }): string {
    return `${prompt.requestId}\u0000${prompt.occurrence ?? ''}`;
  }

  async function resolveApproval(response: ApprovalResponse): Promise<void> {
    const threadId = pane.threadId;
    if (!threadId || access.respond !== 'granted') return;
    await ignoringAlreadyHandled(RespondToApproval(threadId, response));
  }

  async function resolveUserInput(response: UserInputResponse): Promise<void> {
    const threadId = pane.threadId;
    if (!threadId || access.respond !== 'granted') return;
    await ignoringAlreadyHandled(RespondToUserInput(threadId, response));
  }

  function handlePromptResolved(): void {
    userInputCustomAnswer = '';
    resetTextareaHeight();
  }

  function handlePromptError(message: string, err?: unknown): void {
    pane.setGeneralError(message, err);
  }

  let releaseDraftRegistration: (() => void) | null = null;
  let releaseUploadWaiter: (() => void) | null = null;
  let releaseThreadGone: (() => void) | null = null;

  onMount(() => {
    releasePlanEvents = retainProposedPlanEventListener(() => pane.threadId);
    // The pane's ensureMaterializedThread() flow looks up the draft
    // store via this registry so it can adopt the new thread id after
    // CreateThread returns. ChatView typically registers the same store
    // on its own mount; the registry's first-wins semantics make this
    // call a no-op there (and the returned dispose a no-op too) so the
    // single owner stays the parent. We still register here so a
    // standalone Composer mount (tests, future design-only composer
    // path) has a working registration.
    releaseDraftRegistration = registerComposerDraft(pane.paneId, draft);
    releaseUploadWaiter = draft.registerUploadWaiter(() => surface?.waitForUploads() ?? Promise.resolve());
    // A save answering not_found is the deletion broadcast arriving early.
    releaseThreadGone = draft.registerThreadGoneHandler(applyThreadDeleted);
    releaseActivityRail = activityRail.mount();
  });

  onDestroy(() => {
    disposed = true;
    releasePlanEvents?.();
    releaseDraftRegistration?.();
    releaseDraftRegistration = null;
    releaseUploadWaiter?.();
    releaseUploadWaiter = null;
    releaseThreadGone?.();
    releaseThreadGone = null;
    releaseActivityRail?.();
    releaseActivityRail = null;
  });
</script>

<div class="composer-frame relative px-6 pb-2 compact:px-2 pointer-events-none">
  {#if !railVisible}
    <!-- The spacer and working row share the same chip metrics. -->
    <div aria-hidden="true" data-testid="composer-activity-reserve" class="pb-px">
      <div class="{activityRailRowClasses} px-1">
        <span class="{activityRailChipClasses} shrink-0">{'\u200B'}</span>
      </div>
    </div>
  {/if}
  <!-- The caption floats above the card from this box, which carries the
       card's width so the two share their edges; the card itself clips
       (overflow-hidden) and could not host it. -->
  <div class="pointer-events-none relative mx-auto w-full" style={columnStyle}>
  {#if showDictation && dictation}
    <ComposerDictationCaption session={dictation} />
  {/if}
  <div
    bind:this={composerRoot}
    inert={draft.moving}
    aria-busy={draft.moving}
    class="composer-root pointer-events-none w-full"
    role="region"
    aria-label="Message Composer"
    data-testid="composer-root"
    ondragenter={(event) => surface?.handleDragEnter(event)}
    ondragover={(event) => surface?.handleDragOver(event)}
    ondragleave={(event) => surface?.handleDragLeave(event)}
    ondrop={(event) => surface?.handleDrop(event)}
  >
    {#if stoppingTurn}
      {#key stoppingTurn}
        <StoppingTurn {pane} turnId={stoppingTurn} canTerminate={access.send === 'granted'} />
      {/key}
    {/if}
    {#if pane.threadId && providerHasFeature(pane.thread?.provider, 'asyncQuestions')}
      <RenderBoundary label="Agent questions" testId="async-question-error">
      {#key pane.threadId}<AsyncQuestionPicker threadId={pane.threadId} workspacePath={paneWorkspacePath(pane)} />{/key}
      </RenderBoundary>
    {/if}
    {#if railVisible}
      {#key pane.threadId}
      <ActivityRail
        {pane}
        bg={activityRail.bg}
        wakes={activityRail.wakes}
        workflows={activityRail.workflows}
        tray={activityRail.tray}
        agents={activityRail.agents}
        clock={activityRail.clock}
        inputRequest={hasUserInputPrompt ? activeUserInput : null}
        inputCollapsed={userInputCollapsed}
        onToggleInput={() => pane.toggleActivityRailInputCollapsed()}
      />
      {/key}
    {/if}

    {#if !hasInteractivePrompt && draft.showRecoveryWarning}
      <div class="mb-1 flex items-center gap-2 rounded-lg border border-warning/30 bg-surface-0 pl-3 pr-1 py-1 text-xs text-warning">
        <span class="flex-1" role="status">Some of this draft may already have been sent. Check for a reply before resending.</span>
        <IconButton label="Dismiss recovery warning" size="xs" onClick={draft.dismissRecoveryWarning}>
          <Icon icon={X} size={14} />
        </IconButton>
      </div>
    {/if}

    <ComposerInputSurface
      bind:this={surface}
      {pane}
      {draft}
      value={inputValue}
      disabled={inputDisabled}
      readOnly={pendingMessage && !hasUserInputPrompt}
      {placeholder}
      oninput={handleInputValue}
      onSubmitEnter={submitFromEnter}
      onKeydown={claimKeydown}
      onKeydownAfterPopovers={claimHistoryRecallKey}
      editsDraft={!hasUserInputPrompt}
      showDraftRows={!hasInteractivePrompt}
      shellPrefix={shellMode}
      attachAccess={access.attach}
      {blockAttachment}
      attachmentsDeferred={hasInteractivePrompt}
      uploadThreadId={threadIdForUpload}
      ensureUploadThreadId={ensureThreadIdForUpload}
    >
      {#snippet leading()}
        {#if activeApproval}
          {#key promptKey(activeApproval)}
            <ComposerPendingApprovalPanel
              approval={activeApproval}
              count={blockingApprovals.length}
              access={access.respond}
              onResolve={resolveApproval}
              onError={handlePromptError}
            />
          {/key}
        {:else if activeUserInput && pane.threadId}
          {#key userInputKey}
            <ComposerPendingUserInputPanel
              bind:this={userInputPanel}
              request={activeUserInput}
              access={access.respond}
              customAnswer={userInputCustomAnswer}
              collapsed={userInputCollapsed}
              onScreen={isPaneOnScreen(pane.paneId)}
              setCustomAnswerText={(value) => {
                userInputCustomAnswer = value;
                queueMicrotask(() => surface?.autosizeInput());
              }}
              onResolve={resolveUserInput}
              onResolved={handlePromptResolved}
              onError={handlePromptError}
              threadId={pane.threadId}
              workspacePath={paneWorkspacePath(pane)}
            />
          {/key}
        {/if}
      {/snippet}
      {#snippet trailing(attachment)}
        <ComposerToolbar
          {attachment}
          {pane}
          {canSend}
          {isTurnActive}
          sendInFlight={isSendInFlight(pane.threadId, pane.sendInFlight)}
          sendPending={pendingMessage}
          {sendAction}
          {sendLabel}
          sendDisabledReason={preparingSend
            ? 'Preparing message…'
            : shellBlockedReason
            ? shellBlockedReason
            : interruptPending
            ? 'Wait for the stop or message edit to finish'
            : grantBlockedTitle(access.send)}
          hasCurrentPlan={Boolean(latestPlanItem)}
          planCommentCount={hasDraftDiffReviewComments ? activeDiffReviewDraftComments.length : latestPlanDraftComments.length}
          hideSendButton={hasInteractivePrompt}
          dictation={showDictation ? dictation : null}
          onSend={() => send()}
          onSendWithoutPlanComments={(hasDraftPlanComments || hasDraftDiffReviewComments) && hasDraftContent ? () => send(false) : undefined}
          onSendInNewThread={hasPlanImplementAction ? sendPlanToNewThread : undefined}
          onInterrupt={interrupt}
        />
      {/snippet}
    </ComposerInputSurface>

    {#if shellMode}
      <!-- One fixed-height line, so entering and leaving shell mode moves
           the card by exactly this row and nothing reflows inside it. -->
      <div
        class="flex h-5 items-center gap-1.5 bg-surface-0 px-4 text-[0.6875rem] leading-none text-fg-subtle"
        aria-live="polite"
        data-testid="composer-shell-hint"
      >
        <span class="font-mono text-accent" aria-hidden="true">$</span>
        {#if shellBlockedReason}
          <span class="truncate text-warning">{shellBlockedReason}</span>
        {:else}
          <span class="truncate">
            {#if hasStagedWorktreeIntent(pane.thread)}
              Runs in the new worktree
            {:else}
              Runs in <span class="font-mono text-fg-muted">{pathBasename(paneWorkspacePath(pane) ?? '') || 'the workspace'}</span>
            {/if}
            · the output is sent to the agent
          </span>
        {/if}
      </div>
    {/if}
    {#if !hasInteractivePrompt && preparingWorktree}
      <div
        class="bg-surface-0 px-4 pb-1 text-[0.6875rem] text-text-secondary/70"
        aria-live="polite"
        data-testid="composer-worktree-preparing"
      >
        Preparing worktree...
      </div>
    {/if}

  </div>
  </div>
</div>

<style>
  :global(.layout-compact) .composer-frame {
    padding-bottom: max(0.375rem, env(safe-area-inset-bottom));
  }
  /* Fail-safe hit-testing inside the floating composer overlay: direct
     children of composer-root catch input by default (opaque hints, errors,
     pickers, render-boundary fallbacks, and future children). Only the
     transparent strip containers pass through to the timeline, opting their
     opaque panels and interactive controls back in. Layered in `components`
     so Tailwind `pointer-events-*` utilities always win when a control opts
     out (note: `main.ts` imports `App` before `app.css`, so this layer sits
     below Tailwind's `base`, which is safe here because preflight sets no
     `pointer-events`). */
  @layer components {
    .composer-root > :global(:is(div, section, p, form, aside)) {
      pointer-events: auto;
    }
    .composer-root > :global(:is([data-testid='activity-rail'], .composer-grid, [data-stopping-turn])) {
      pointer-events: none;
    }
    .composer-root :global([data-testid='activity-rail'] > [data-activity-rail-panel]) {
      pointer-events: auto;
    }
    .composer-root :global(:is(.composer-controls, [data-stopping-turn]) :is(button, a, [role='button'])) {
      pointer-events: auto;
    }
  }
  /* Give controls and populated clusters their own shade, even when
     wrapped. An empty cluster would still cast a shadow with spread. */
  .composer-root :global(.composer-controls > :is(
    button, [role='status'], div:has(button, [role='status'], [data-composer-meter])
  )) {
    position: relative;

    &::before {
      content: '';
      position: absolute;
      inset: 0;
      z-index: -1;
      pointer-events: none;
      border-radius: inherit;
      background: var(--color-surface-0);
      box-shadow: 0 0 0.5rem 0.125rem var(--color-surface-0);
    }
  }
</style>
