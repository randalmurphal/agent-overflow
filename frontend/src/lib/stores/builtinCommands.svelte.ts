import { selectedBackend } from './selectedBackend.svelte';
// Built-in command registration. Wires command ids to mutations that talk to
// the existing stores/bindings. Kept in its own module so tests can register
// a smaller surface without dragging in every dependency the real app uses.
//
// IMPORTANT — context contract. CommandContext is assembled by App.svelte per
// invocation, so these run callbacks must receive the *current* active thread
// via ctx rather than closing over a cached value.

import { confirmsThreadDelete } from './assistants.svelte';
import { tick } from 'svelte';
import { SIDEBAR_JUMP_LIMIT } from './sidebarThreadOrder';
import { cycleGroupJumpMode, isJumpModifierHeld } from './keyboardModifiers.svelte';
import { isEmptyDraftCleanupPending, settleEmptyDraftCleanup } from './emptyDraftCleanup';
import type { ThreadPane } from './thread.svelte';
import type { Thread } from '../types/models';
import type { TerminalHandle } from '../types/terminal';
import { startTerminal } from './eventsTerminal';
import type { WorkspaceRef } from '../types/git';
import { registerCommand, type CommandContext, type CommandFlags } from './commandRegistry.svelte';
import { providerSupports } from '../providers/catalog';
import { closeCheatSheet, isCheatSheetOpen, openCheatSheet } from './cheatSheet.svelte';
import { closeMessageSearch, isMessageSearchOpen, openMessageSearch } from './messageSearch.svelte';
import { closePalette, isPaletteOpen, openPalette } from './palette.svelte';
import { airspaceSurfaces } from '../utils/paneAirspace.svelte';
import { closeThreadPicker, isThreadPickerOpen, openThreadPicker } from './threadPicker.svelte';
import { toggleAccountSwitcher } from './accountSwitcher.svelte';
import { addErrorToast, addToast } from './toast.svelte';
import { getActiveTurn, isSendInFlight } from './threadStatuses.svelte';
import {
  getFocusedPaneId,
  paneCommandTarget,
  moveFocusedPane,
  openThreadFromNavigation,
  openThreadInNewPane,
  openThreadInPane,
  syncThreadReply,
  togglePanePromotion,
} from './panes.svelte';
import { threadRowFrameMark } from './threadRowFrames';
import { closePaneFind, hasPaneFindBarFocus, hasPaneFindProvider, isPaneFindOpen, paneFindTarget } from './paneFind.svelte';
import { openPaneFindForReader } from './paneFindSeed';
import { closePaneById } from './companionPanes.svelte';
import { closeFocusedBrowserTab, isBrowserAddressUnavailable, isBrowserClosedTabMissing, isBrowserPaneUnattached } from './browserActions';
import { isReplayingBrowserPageChord } from './browserPageChords';
import { getThreadById } from './threads.svelte';
import { threadMachineCallable } from './attachedBackends.svelte';
import { openTerminalThread } from './threadCreation.svelte';
import {
  archiveThreadAction,
  deleteThreadAction,
  forkThreadAction,
  type ThreadActionCtx,
} from './threadRowActions';
import { userFacingError } from '../utils/userFacingError';
import {
  getTerminalFocused,
  getExistingThreadTerminalState,
  terminalStateKeyForPane,
} from './terminalStore.svelte';
import { gitAttemptFailure, pullWorkspace, pushWorkspace } from './gitActions';
import {
  ApprovalResponse,
  CloseTerminal,
  OpenTerminal,
  RefreshTerminal,
  RespondToApproval,
  RespondToUserInput,
  TerminalOpenOptions,
  UpdateThreadMode,
  UserInputResponse,
} from './bindings';
import { cycleMode } from '../utils/modeCycle';
import { isScratchThreadMode } from '../utils/threadModes';
import { reportNonBenignInterruptError, runInterrupt } from './threadInterrupt.svelte';
import { getSettings, updateSetting } from './settings.svelte';
import { openReviewCompanion, reviewSubjectForPane } from './threadPaneCompanions';
import { requestThreadActionConfirmation } from './threadActionConfirmations.svelte';
import {
  clearSidebarCursor,
  getSidebarCursorThreadId,
  isSidebarCursorActivatable,
} from './sidebarCursor.svelte';
import {
  getSidebarPeek,
  jumpSidebarRailTile,
  openSidebarPeek,
  sidebarPresentation,
  stepSidebarRailCursor,
  stepSidebarRailTile,
  toggleSidebarCollapsed,
} from './sidebarLayout.svelte';
import {
  toggleComposerPicker,
  type ComposerPickerId,
} from './composerPickerRegistry.svelte';
import { toggleComposerDictation } from './dictation.svelte';
import { toggleReadAloud } from './readAloud.svelte';
import { requestPickerToggleInput, type GitDialogKind } from './uiChannels';
import { startPaneTitleRename } from './paneTitleRename';
import { registerWorkflowCommands } from './workflowCommands.svelte';
import { isIssuesPaneFocused, registerIssuesCommands } from './issuesCommands';
import { isPullsPaneFocused, registerPullsCommands } from './pullsCommands.svelte';
import { isBrowserPaneFocused, registerBrowserCommands } from './browserCommands.svelte';
import {
  getWorkflowsOverlayTop,
  isWorkflowsPaneFocused,
} from './workflowsOverlay.svelte';
import { focusedPaneDetailOpen, focusedToolKind, isToolAvailable } from './toolPanes.svelte';
import {
  escapeSettingsOverlay,
  isSettingsOpen,
  openSettingsOverlay,
} from './settingsOverlay.svelte';
import { isCompactLayout } from './layoutMode.svelte';
import { hasScope } from '../transport/scopes';
import { modKeySymbol } from '../utils/platform';

export interface BuiltinCommandHooks {
  openThreadForm: () => void;
  // Opens the new-thread form in a new pane (renamed to disambiguate
  // from panes.svelte#openThreadInNewPane, which opens an existing
  // thread in a new pane).
  openThreadFormInNewPane?: () => void;
  // Opens the Commit or Create PR/MR dialog hosted by the pane's git control.
  openGitDialog: (paneId: string, dialog: GitDialogKind) => void;
  focusThreadSearch: () => void;
  requestThreadJump: (index: number) => void;
  requestNextAttention: (pane: ThreadPane | null) => void;
  // Focus and the terminal drawer are DOM work, which lives in components/:
  // the app hands those capabilities in.
  /** Whether a text caret is inside pane `paneId`. */
  isEditingFocusedIn: (paneId: string) => boolean;
  /** Moves the caret into pane `paneId`'s composer. */
  carryCaretIntoPane: (paneId: string) => void;
  /** Focuses the pane left (-1) or right (1) of the focused one. */
  navigateToAdjacentPane: (direction: -1 | 1) => boolean;
  /** Opens or closes `pane`'s terminal drawer, moving focus with it. */
  toggleTerminal: (pane: ThreadPane) => void;
}

function withActiveThread(
  ctx: CommandContext,
  run: (thread: Thread, pane: ThreadPane) => void | Promise<void>,
): void {
  const pane = ctx.pane;
  if (!pane || !ctx.hasActiveThread || !pane.thread) {
    addToast('warning', 'Open a thread before running this command.');
    return;
  }
  void run(pane.thread, pane);
}

/**
 * Run a command whose subject is a CHECKOUT. A draft placeholder names one
 * as well as a persisted row does, so this asks for the workspace rather
 * than for a thread id — the refusal is "this pane has no repository", not
 * "start the thread first".
 */
function withWorkspace(
  ctx: CommandContext,
  run: (workspace: WorkspaceRef, pane: ThreadPane) => void | Promise<void>,
): void {
  const pane = ctx.pane;
  if (!pane || !ctx.hasActiveThread || !pane.thread) {
    addToast('warning', 'Open a thread before running this command.');
    return;
  }
  const workspace = pane.workspace;
  if (!workspace) {
    addToast('warning', 'This thread has no workspace.');
    return;
  }
  void run(workspace, pane);
}

/** Open the review companion on the pane's checkout. `withWorkspace` has
 *  already proven there is one, so the subject resolves. */
function openWorkspaceReview(pane: ThreadPane): void {
  const subject = reviewSubjectForPane(pane);
  if (!subject) return;
  void openReviewCompanion(pane.paneId, subject, { scope: 'workspace', userInitiated: true });
}

/**
 * Run a command whose target only exists while the full sidebar search field
 * is rendered (docked or full peek). Opening the full peek keeps the rail
 * choice intact and leaves focus to hold the peek until dismissed.
 */
function withSidebarSearchVisible(run: () => void): void {
  if (sidebarPresentation() === 'docked' || getSidebarPeek()?.kind === 'all') {
    run();
    return;
  }
  openSidebarPeek();
  void tick().then(run);
}

function commandThreadActionCtx(thread: Thread, pane: ThreadPane): ThreadActionCtx {
  return {
    thread,
    isActive: pane.threadId === thread.id,
    clearPane: () => pane.clear(),
    switchPane: async (next) => { await openThreadInPane(next, pane); },
    reportError: (msg, err) => pane.setGeneralError(msg, err),
    replacePaneThread: (next) => pane.replaceThread(next),
  };
}

// Cycle the focused pane's active terminal tab forward (+1) or back (-1),
// wrapping at the ends. Resolves the same per-pane terminal handle the surface
// mounted (terminalStateKeyForPane), mirroring terminal.refresh. No-op when the
// pane has fewer than two tabs.
function switchTerminalTab(ctx: CommandContext, direction: 1 | -1): void {
  const pane = ctx.pane;
  if (!pane) return;
  const state = getExistingThreadTerminalState(
    terminalStateKeyForPane(pane.threadId, pane.paneId),
  );
  if (!state || state.tabs.length < 2) return;
  const index = state.tabs.findIndex((t) => t.terminalID === state.activeTerminalID);
  if (index < 0) return;
  const count = state.tabs.length;
  const next = state.tabs[(index + direction + count) % count];
  state.setActive(next.terminalID);
  // The surface keys TerminalBody on activeTerminalID, so the switch remounts
  // it and drops xterm focus. Signal the surface to re-focus the body so the
  // cursor follows the user into the tab (parity with clicking a tab).
  pane.requestTerminalFocus();
}

export function registerBuiltinCommands(hooks: BuiltinCommandHooks): void {
  const {
    openThreadForm,
    openThreadFormInNewPane,
    openGitDialog,
    focusThreadSearch,
    requestThreadJump,
    requestNextAttention,
    isEditingFocusedIn,
    carryCaretIntoPane,
    navigateToAdjacentPane,
    toggleTerminal,
  } = hooks;

  registerCommand({
    id: 'palette.open',
    label: 'Command Palette: Open',
    description: 'Open the command palette.',
    icon: modKeySymbol(),
    editableReachable: true,
    run: (ctx) => {
      if (isPaletteOpen()) closePalette();
      else openPalette(ctx.paneId);
    },
  });

  registerCommand({
    id: 'palette.close',
    dismissesSurface: true,
    label: 'Command Palette: Close',
    icon: '✕',
    when: 'paletteOpen',
    run: () => closePalette(),
  });

  registerCommand({
    id: 'help.keybindings',
    label: 'Help: Show Keyboard Shortcuts',
    description: 'Open the cheat sheet of every command and its current binding.',
    icon: '?',
    editableReachable: true,
    run: () => {
      if (isCheatSheetOpen()) closeCheatSheet();
      else openCheatSheet();
    },
  });

  registerCommand({
    id: 'help.keybindings.close',
    dismissesSurface: true,
    label: 'Help: Close Keyboard Shortcuts',
    when: 'cheatSheetOpen',
    run: () => closeCheatSheet(),
  });

  registerCommand({
    id: 'thread.new',
    label: 'Thread: New',
    icon: '+',
    when: 'threadsOperate',
    editableReachable: true,
    run: () => openThreadForm(),
  });

  registerCommand({
    id: 'thread.newPane',
    label: 'Thread: New in New Pane',
    icon: '+',
    // Compact shows one thread pane; a second one is a screen Back can
    // only leave for the list.
    when: 'threadsOperate && !compactLayout',
    editableReachable: true,
    run: () => openThreadFormInNewPane?.(),
  });

  registerCommand({
    id: 'pane.close',
    label: 'Pane: Close Focused',
    icon: '×',
    // It closes the pane the screen shows (paneCommandTarget), and nothing
    // on the compact list. A browser pane whose attach has not answered
    // closes neither a tab nor itself: the chord is not taken.
    when: '!terminalFocus && !noPaneTarget && !browserPaneUnattached',
    editableReachable: true,
    run: () => {
      // A browser companion closes a TAB; the pane goes with its last tab
      // (browserCompanion.svelte.ts). Focus stays where it is.
      if (closeFocusedBrowserTab()) return;
      const target = paneCommandTarget();
      if (!target) return;
      // A caret typing in the closed pane goes to the pane focus falls to.
      const carrying = isEditingFocusedIn(target);
      closePaneById(target);
      const nextFocused = getFocusedPaneId();
      if (carrying && nextFocused) carryCaretIntoPane(nextFocused);
    },
  });

  // Pane navigation stays reachable from inside a focused terminal: the default
  // vim chords (alt+h/l, alt+shift+h/l) are un-gated here AND in the Go
  // defaults, and TerminalBody's xterm key handler lets those configured chords
  // bubble out instead of writing them to the PTY.
  registerCommand({
    id: 'pane.focusLeft',
    label: 'Pane: Focus Left',
    icon: '←',
    editableReachable: true,
    run: () => {
      navigateToAdjacentPane(-1);
    },
  });

  registerCommand({
    id: 'pane.focusRight',
    label: 'Pane: Focus Right',
    icon: '→',
    editableReachable: true,
    run: () => {
      navigateToAdjacentPane(1);
    },
  });

  registerCommand({
    id: 'pane.moveLeft',
    label: 'Pane: Move Left',
    icon: '⇠',
    editableReachable: true,
    run: () => { moveFocusedPane(-1); },
  });

  registerCommand({
    id: 'pane.moveRight',
    label: 'Pane: Move Right',
    icon: '⇢',
    editableReachable: true,
    run: () => { moveFocusedPane(1); },
  });

  // Compact shows one pane at a time; the layout store refuses a promotion
  // there, so the command is not offered.
  registerCommand({
    id: 'pane.togglePromoted',
    label: 'Pane: Maximize or Restore',
    icon: '⤢',
    when: '!compactLayout',
    editableReachable: true,
    run: () => {
      const paneId = getFocusedPaneId();
      if (paneId) togglePanePromotion(paneId);
    },
  });

  registerCommand({
    id: 'review.toggle',
    label: 'Toggle review pane',
    icon: '▥',
    when: 'hasActiveThread && !anyModalOpen && !terminalFocus',
    editableReachable: true,
    run: (ctx) => {
      if (ctx.pane?.showReviewPane) ctx.pane.toggleReviewPane();
      else withWorkspace(ctx, (_workspace, pane) => pane.toggleReviewPane());
    },
  });

  registerCommand({
    id: 'thread.rename',
    label: 'Thread: Rename',
    icon: 'A',
    when: 'hasActiveThread && threadsOperate',
    run: (ctx) =>
      withActiveThread(ctx, (_thread, pane) => {
        if (!pane.threadId) {
          addToast('warning', 'Start the thread before renaming it.');
          return;
        }
        if (!startPaneTitleRename(pane.paneId)) {
          addToast('warning', 'The thread title is not editable here.');
        }
      }),
  });

  registerCommand({
    id: 'thread.archive',
    label: 'Thread: Archive',
    icon: '▤',
    when: 'hasActiveThread && threadsOperate',
    run: (ctx) =>
      withActiveThread(ctx, async (t, pane) => {
        if (!pane.threadId) {
          addToast('warning', 'Start the thread before archiving it.');
          return;
        }
        const actionCtx = commandThreadActionCtx(t, pane);
        if (getSettings().confirmArchive) {
          requestThreadActionConfirmation('archive', actionCtx);
          return;
        }
        await archiveThreadAction(actionCtx);
      }),
  });

  registerCommand({
    id: 'thread.delete',
    label: 'Thread: Delete',
    icon: '✕',
    when: 'hasActiveThread && threadsOperate',
    run: (ctx) =>
      withActiveThread(ctx, async (t, pane) => {
        if (!pane.threadId) {
          addToast('warning', 'Start the thread before deleting it.');
          return;
        }
        const actionCtx = commandThreadActionCtx(t, pane);
        if (confirmsThreadDelete([t])) {
          requestThreadActionConfirmation('delete', actionCtx);
          return;
        }
        await deleteThreadAction(actionCtx);
      }),
  });

  registerCommand({
    id: 'thread.fork',
    label: 'Thread: Fork',
    icon: '⎇',
    when: 'canForkActiveThread && threadsOperate',
    run: (ctx) =>
      withActiveThread(ctx, async (t, pane) => {
        if (!pane.threadId) {
          addToast('warning', 'Start the thread before forking it.');
          return;
        }
        await forkThreadAction({
          thread: t,
          isActive: pane.threadId === t.id,
          clearPane: () => pane.clear(),
          switchPane: async (next) => { await openThreadInPane(next, pane); },
          reportError: (msg, err) => pane.setGeneralError(msg, err),
        });
      }),
  });

  registerCommand({
    id: 'thread.interrupt',
    label: 'Thread: Interrupt Turn',
    icon: '■',
    when: 'hasActiveThread && threadsOperate && threadCallable && (turnActive || sendInFlight || hasPendingPrompt) && !anyModalOpen',
    editableReachable: true,
    run: (ctx) => {
      // Industry-pattern interrupt: clear UI state synchronously,
      // dispatch every backend RPC fire-and-forget, let the natural
      // turn_completed event reconcile state when it lands. The user
      // perceives the stop in the same render tick as the keystroke;
      // backend abort propagation runs in parallel.
      //
      // References:
      //   - claude-code-source-code/src/screens/REPL.tsx:2106-2163
      //     `onCancel`: runs `resetLoadingState()` synchronously,
      //     fires `abortController.abort('user-cancel')` without
      //     awaiting, calls `mrOnTurnComplete(messages, true)` to
      //     synthesize completion locally.
      //   - codex/codex-rs/tui/src/chatwidget.rs:5435-5446 +
      //     submit_op at 10964-10985: Esc → `submit_op(Op::Interrupt)`
      //     is non-blocking (`codex_op_tx.send(...)` then `return true`).
      //     Spinner clears when `EventMsg::TurnAborted` arrives.
      //
      // Errors from the RPCs are absorbed via isBenignInterruptError
      // (no-active-turn / already-resolved races against
      // control_cancel_request from the CLI). Pathological failures
      // surface as a banner so a real provider crash doesn't get
      // swallowed.
      const pane = ctx.pane;
      if (!pane) return;
      const threadID = pane.threadId;
      if (!threadID) return;
      const userInput = pane.pendingUserInputs[0];
      const approval = pane.pendingApprovals[0];

      if (userInput) {
        pane.removeUserInput(userInput.requestId);
        void RespondToUserInput(threadID, new UserInputResponse({
          requestId: userInput.requestId,
          occurrence: userInput.occurrence,
          decision: 'decline',
          answers: {},
        })).catch((err) => reportNonBenignInterruptError(pane, err));
      } else if (approval) {
        pane.removeApproval(approval.requestId);
        void RespondToApproval(threadID, new ApprovalResponse({
          requestId: approval.requestId,
          occurrence: approval.occurrence,
          decision: 'cancel',
        })).catch((err) => reportNonBenignInterruptError(pane, err));
      }
      // The Stop owns the optimistic clear and asks first when a
      // background agent would die with the turn.
      runInterrupt(pane);
    },
  });

  registerCommand({
    id: 'mode.cycle',
    label: 'Agent Mode: Toggle Chat ↔ Plan',
    description: 'Toggle the active chat thread between chat and plan agent modes. No-op on side chats.',
    icon: '⇆',
    when: 'hasActiveThread && threadsOperate && !paletteOpen && !anyModalOpen',
    editableReachable: true,
    run: (ctx) =>
      withActiveThread(ctx, async (t, pane) => {
        // A side chat's mode is `scratch` until Keep restores the one
        // recorded at the fork, and UpdateThreadMode refuses to move it.
        if (isScratchThreadMode(t.mode)) return;
        const next = cycleMode(t.mode);
        // Applied wherever the emptied draft's in-flight delete leaves the pane.
        if (isEmptyDraftCleanupPending(pane.threadId)) await settleEmptyDraftCleanup(pane.threadId);
        if (pane.hasDraftPlaceholder) {
          pane.setDraftPlaceholderMode(next);
          return;
        }
        const threadId = pane.threadId;
        if (!threadId) return;
        try {
          const mark = threadRowFrameMark();
          const updated = (await UpdateThreadMode(threadId, next)) as Thread;
          syncThreadReply(updated, mark);
        } catch (err) {
          addErrorToast(userFacingError(err), err);
        }
      }),
  });

  for (let i = 1; i <= SIDEBAR_JUMP_LIMIT; i += 1) {
    const index = i;
    registerCommand({
      id: `thread.jump.${i}`,
      label: `Thread: Jump to Front Burner ${i}`,
      description: 'Open the numbered front-burner pinned thread in sidebar order (or active group-jump target while Mod+G is held).',
      icon: String(i),
      editableReachable: true,
      // No expand: the hook resolves the pin without the rendered sidebar.
      run: () => requestThreadJump(index),
    });
  }

  registerCommand({
    id: 'thread.jump.group',
    label: 'Thread: Group Jump Mode',
    description: 'Hold Mod and press G to jump within the current group or across visible groups with 1-9.',
    icon: 'G',
    when: 'jumpModifierHeld && !anyModalOpen',
    editableReachable: true,
    run: () => { cycleGroupJumpMode(); },
  });

  // Sidebar visual cursor — a floating highlight over a sidebar row
  // that does NOT take DOM focus. mod+j / mod+k step it; mod+enter /
  // mod+shift+enter activate it. First press lands on the focused
  // pane's thread (cold-start anchor); subsequent presses wrap.
  registerCommand({
    id: 'sidebar.cursor.down',
    label: 'Sidebar: Move Cursor Down',
    description: 'Move the sidebar selection cursor down one row.',
    icon: '↓',
    when: '!anyModalOpen && !overlayOpen',
    editableReachable: true,
    run: (ctx) => { stepSidebarRailCursor(1, ctx.pane?.threadId ?? null); },
  });

  registerCommand({
    id: 'sidebar.cursor.up',
    label: 'Sidebar: Move Cursor Up',
    description: 'Move the sidebar selection cursor up one row.',
    icon: '↑',
    when: '!anyModalOpen && !overlayOpen',
    editableReachable: true,
    run: (ctx) => { stepSidebarRailCursor(-1, ctx.pane?.threadId ?? null); },
  });

  registerCommand({
    id: 'sidebar.rail.next',
    label: 'Sidebar: Next Rail Tile',
    description: 'Open the next project or Assistants peek along the collapsed sidebar rail.',
    icon: '↓',
    when: '!anyModalOpen && !overlayOpen',
    editableReachable: true,
    run: () => stepSidebarRailTile(1),
  });

  registerCommand({
    id: 'sidebar.rail.previous',
    label: 'Sidebar: Previous Rail Tile',
    description: 'Open the previous project or Assistants peek along the collapsed sidebar rail.',
    icon: '↑',
    when: '!anyModalOpen && !overlayOpen',
    editableReachable: true,
    run: () => stepSidebarRailTile(-1),
  });

  registerCommand({
    id: 'sidebar.rail.jump.0',
    label: 'Sidebar: Jump to Rail Assistants',
    description: 'Open or close the Assistants peek from the collapsed sidebar rail.',
    icon: '0',
    when: '!anyModalOpen && !overlayOpen',
    editableReachable: true,
    run: () => jumpSidebarRailTile(0),
  });

  for (let i = 1; i <= SIDEBAR_JUMP_LIMIT; i += 1) {
    const index = i;
    registerCommand({
      id: `sidebar.rail.jump.${i}`,
      label: `Sidebar: Jump to Rail Project ${i}`,
      description: 'Open or close the numbered project peek from the collapsed sidebar rail.',
      icon: String(i),
      when: '!anyModalOpen && !overlayOpen',
      editableReachable: true,
      run: () => jumpSidebarRailTile(index),
    });
  }

  registerCommand({
    id: 'thread.nextAttention',
    label: 'Thread: Next Needing You',
    description: 'Jump to the next thread waiting on you, or with unread activity.',
    icon: '!',
    when: '!anyModalOpen && !overlayOpen',
    editableReachable: true,
    run: (ctx) => requestNextAttention(ctx.pane),
  });

  registerCommand({
    id: 'sidebar.cursor.open',
    label: 'Sidebar: Open Cursor Thread',
    description: 'Open the thread under the sidebar cursor in the focused pane.',
    icon: '↵',
    when: 'sidebarCursorActive && !anyModalOpen && !overlayOpen',
    editableReachable: true,
    run: (ctx) => {
      if (!isSidebarCursorActivatable()) return;
      const id = getSidebarCursorThreadId();
      if (!id) return;
      const thread = getThreadById(id);
      if (!thread) return;
      const targetPane = ctx.pane ?? null;
      clearSidebarCursor();
      void openThreadFromNavigation(thread, targetPane);
    },
  });

  registerCommand({
    id: 'sidebar.cursor.openInNewPane',
    label: 'Sidebar: Open Cursor Thread in New Pane',
    description: 'Open the thread under the sidebar cursor in a new pane.',
    icon: '↵',
    when: 'sidebarCursorActive && !compactLayout && !anyModalOpen && !overlayOpen',
    editableReachable: true,
    run: () => {
      if (!isSidebarCursorActivatable()) return;
      const id = getSidebarCursorThreadId();
      if (!id) return;
      const thread = getThreadById(id);
      if (!thread) return;
      clearSidebarCursor();
      void openThreadInNewPane(thread);
    },
  });

  // Composer toolbar pickers — each chord toggles its menu (open if
  // closed, close if open). The actual menu component publishes a
  // handle via composerPickerRegistry on mount; the chord routes to
  // whichever pane currently has focus.
  const composerPickers: Array<[ComposerPickerId, string]> = [
    ['model', 'Composer: Toggle Model Picker'],
    ['effort', 'Composer: Toggle Effort Picker'],
    ['access', 'Composer: Toggle Access Mode'],
    ['branch', 'Composer: Toggle Branch Picker'],
    ['options', 'Composer: Toggle Thread Options'],
  ];
  for (const [pickerId, label] of composerPickers) {
    registerCommand({
      id: `composer.picker.${pickerId}`,
      label,
      icon: '⌃',
      when: 'hasActiveThread',
      editableReachable: true,
      run: (ctx) => {
        toggleComposerPicker(ctx.paneId, pickerId);
      },
    });
  }

  registerCommand({
    id: 'composer.dictate',
    label: 'Composer: Start or Stop Dictation',
    description: 'Dictate into the focused composer at the caret. Never sends.',
    icon: '●',
    when: 'hasActiveThread && threadsOperate',
    editableReachable: true,
    run: (ctx) => {
      toggleComposerDictation(ctx.paneId);
    },
  });

  registerCommand({
    id: 'readAloud.toggle',
    label: 'Read Aloud: Pause or Resume',
    description: 'Pause the reply being read aloud, or resume it where it paused.',
    icon: '▶',
    editableReachable: true,
    run: () => {
      toggleReadAloud();
    },
  });

  // mod+/ within any open picker toggles focus between its search
  // input and its result list. Each open picker registers a handler on
  // the picker-toggle channel, so each picker owns its own focus logic.
  registerCommand({
    id: 'picker.toggleInput',
    label: 'Picker: Toggle Input Focus',
    description: 'Move focus between the picker search input and its result list.',
    when: 'anyPickerOpen',
    editableReachable: true,
    run: requestPickerToggleInput,
  });

  registerCommand({
    id: 'search.threads',
    label: 'Threads: Focus Search',
    icon: '⌕',
    run: () => withSidebarSearchVisible(focusThreadSearch),
  });

  // Same behaviour as search.threads under the id the default chord
  // (mod+/) and the search field's hint name, so the keybindings cheat
  // sheet lists "Sidebar: Focus Search" under its own row.
  registerCommand({
    id: 'sidebar.focus-search',
    label: 'Sidebar: Focus Search',
    description: 'Move focus to the sidebar search input.',
    icon: '⌕',
    editableReachable: true,
    run: () => withSidebarSearchVisible(focusThreadSearch),
  });

  registerCommand({
    id: 'sidebar.toggle',
    label: 'Sidebar: Toggle',
    description: 'Collapse the sidebar to a rail, or expand it back to its previous width.',
    icon: '◧',
    // Reachable from the composer: reclaiming horizontal space is
    // something you do mid-sentence, and the composer is a plain
    // textarea with no chord of its own on mod+b.
    editableReachable: true,
    run: () => toggleSidebarCollapsed(),
  });

  registerCommand({
    id: 'search.messages',
    label: 'Search: Messages',
    description: 'Full-text search across every thread title and message.',
    icon: '⌕',
    // Reachable from the composer: you fire this while typing a message, so the
    // chord must survive textarea focus (the sibling sidebar.focus-search above
    // opts in the same way). Without it, App.svelte's editable-target gate
    // swallows the chord.
    editableReachable: true,
    run: (ctx) => {
      if (isMessageSearchOpen()) closeMessageSearch();
      else openMessageSearch(ctx.paneId);
    },
  });

  // The target pane's own find bar, or its target region's
  // (stores/paneFind.svelte.ts; target: `paneCommandTarget`, then
  // `paneFindTarget`). A pane kind with no provider, or a pane under an
  // overlay, leaves the command disabled.
  registerCommand({
    id: 'find.in-pane',
    label: 'Find in Pane',
    description: 'Find text in the focused pane.',
    icon: '⌕',
    when: 'paneFindAvailable && !overlayOpen',
    // Reachable while the composer textarea (or the bar's own input) has focus.
    editableReachable: true,
    run: () => {
      const key = paneFindTarget(paneCommandTarget());
      if (key) openPaneFindForReader(key);
    },
  });

  // Escape and Back close the target pane's bar, from the composer too,
  // but never while an overlay above the pane owns them.
  registerCommand({
    id: 'find.close',
    dismissesSurface: true,
    label: 'Find: Close',
    when: 'paneFindOpen && !overlayOpen',
    editableReachable: true,
    run: () => {
      const key = paneFindTarget(paneCommandTarget());
      if (key) closePaneFind(key);
    },
  });

  registerCommand({
    id: 'search.messages.close',
    dismissesSurface: true,
    label: 'Search: Close Messages',
    when: 'messageSearchOpen',
    run: () => closeMessageSearch(),
  });

  registerCommand({
    id: 'thread.search',
    label: 'Thread: Open Picker',
    description: 'Fuzzy-search threads across every project by title.',
    icon: '⌖',
    run: (ctx) => {
      if (isThreadPickerOpen()) closeThreadPicker();
      else openThreadPicker(ctx.paneId);
    },
  });

  registerCommand({
    id: 'thread.search.close',
    dismissesSurface: true,
    label: 'Thread: Close Picker',
    when: 'threadPickerOpen',
    run: () => closeThreadPicker(),
  });

  // Provider accounts: switching one and reading its remaining quota is the
  // one settings trip that recurs, so it gets a chord of its own. The picker
  // and the provider settings pages share stores/providerAccounts.svelte.ts, so this
  // is a second surface over the same state, not a second implementation.
  //
  // Every provider-account RPC rides `access:admin` (billing identity), so a
  // view-only remote session cannot run any of them. The `when` gate disables the
  // command there — it drops out of the palette and its chord falls through to
  // whatever else is bound — rather than opening a picker whose every action
  // would fail.
  registerCommand({
    id: 'provider.switchAccount',
    label: 'Provider: Switch Account',
    description:
      'Pick a saved provider account and switch to it, with each account’s last-known limits.',
    icon: '⇄',
    when: 'accessAdmin',
    // Matches the composer picker toggles: you reach for an account switch
    // mid-sentence, so the chord has to survive composer focus.
    editableReachable: true,
    run: () => toggleAccountSwitcher(),
  });

  registerCommand({
    id: 'settings.open',
    label: 'Settings: Open',
    icon: '⚙',
    run: () => openSettingsOverlay('theme'),
  });

  registerCommand({
    id: 'settings.close',
    dismissesSurface: true,
    label: 'Settings: Close',
    icon: '✕',
    when: 'settingsOpen',
    // Settings is mostly text fields, and App.svelte only dispatches
    // editable-target chords for editableReachable commands — without this,
    // Esc would be inert from inside every input on the surface. The store's
    // closer blurs before unmounting so the field still commits. On the
    // compact page screen the answer is the rail, one step back.
    editableReachable: true,
    run: () => escapeSettingsOverlay(),
  });

  registerCommand({
    id: 'settings.toggleLowPowerMode',
    label: 'Settings: Toggle Low Power Mode',
    description:
      'Minimize rendering work: instant scroll placement, chunked text reveal, static working indicator. For weaker machines or when running GPU-heavy apps alongside.',
    icon: '⚙',
    run: () => {
      void updateSetting('lowPowerMode', !getSettings().lowPowerMode);
    },
  });

  // The palette half of the quick mute. `notificationSoundsEnabled` is
  // device tier, so this silences THIS screen and leaves every other
  // device (and the notifications themselves) alone. Reachable from a
  // focused text field because alt+shift+m is a mid-sentence press, and
  // ungated because a view-only session owns its own speaker too.
  registerCommand({
    id: 'sound.toggleMute',
    label: 'Notifications: Toggle sound mute',
    description: 'Keep notifications, silence the sound on this screen.',
    icon: '🔇',
    editableReachable: true,
    run: () => {
      void updateSetting(
        'notificationSoundsEnabled',
        !getSettings().notificationSoundsEnabled,
      );
    },
  });

  registerCommand({
    id: 'terminal.toggle',
    label: 'Terminal: Toggle',
    description:
      'Open the terminal and focus it; if it is already open, close it.',
    icon: '▶',
    when: 'hasActiveThread && terminalOperate',
    // Reachable from editable targets so the chord still fires while the
    // xterm <textarea> holds focus — that's the press that closes it.
    editableReachable: true,
    run: (ctx) =>
      withActiveThread(ctx, (_thread, pane) => toggleTerminal(pane)),
  });

  registerCommand({
    id: 'diff.panel.toggle',
    label: 'Review: Toggle Workspace',
    icon: '±',
    when: 'hasActiveThread',
    run: (ctx) =>
      withWorkspace(ctx, (_workspace, pane) => {
        if (pane.showReviewPane) {
          pane.setShowReviewPane(false);
          return;
        }
        openWorkspaceReview(pane);
      }),
  });

  registerCommand({
    id: 'review.open',
    label: 'Review: Open',
    icon: '±',
    when: 'hasActiveThread',
    run: (ctx) =>
      withWorkspace(ctx, (_workspace, pane) => { openWorkspaceReview(pane); }),
  });

  registerCommand({
    id: 'review.close',
    label: 'Review: Close',
    icon: '■',
    when: 'hasActiveThread',
    run: (ctx) =>
      withActiveThread(ctx, (_t, pane) => {
        pane.setShowReviewPane(false);
      }),
  });

  registerCommand({
    id: 'terminal.new',
    label: 'Terminal: Show',
    icon: '▶',
    when: 'hasActiveThread && terminalOperate',
    run: (ctx) =>
      withActiveThread(ctx, (_t, pane) => {
        pane.setShowTerminal(true);
      }),
  });

  registerCommand({
    id: 'terminal.close',
    label: 'Terminal: Hide',
    icon: '■',
    when: 'terminalOpen',
    run: (ctx) =>
      withActiveThread(ctx, (_t, pane) => {
        pane.setShowTerminal(false);
      }),
  });

  registerCommand({
    id: 'terminal.newPane',
    label: 'Terminal: New in New Pane',
    icon: '▶',
    // `terminalFocus || hasActiveThread`, not bare `hasActiveThread`: the
    // xterm escape predicate (TERMINAL_ESCAPE_COMMAND_IDS) evaluates this
    // `when` against a synthetic context that sets only `terminalFocus`, so
    // the command must stay enabled there for mod+shift+~ to bubble out of a
    // focused terminal (the natural place to press it). The
    // `hasActiveThread` arm requires a thread everywhere else — the terminal
    // roots at that thread's project/workspace; a no-thread invocation would
    // mint a project-less terminal with no sidebar surface (the standalone
    // Terminals group was removed). `editableReachable` is the other half of
    // the escape: App.svelte only dispatches editable-target chords for
    // editableReachable commands, so without it the chord would no-op from
    // the xterm <textarea>.
    when: 'terminalFocus || (hasActiveThread && terminalOperate)',
    editableReachable: true,
    run: (ctx) => {
      const thread = ctx.pane?.thread;
      void openTerminalThread({
        projectId: thread?.projectId,
        cwd: thread?.workspacePath,
      });
    },
  });

  registerCommand({
    id: 'terminal.refresh',
    label: 'Terminal: Refresh',
    description: 'Repaint the active terminal.',
    icon: '↻',
    // `terminalFocus || terminalOpen`, not bare `terminalOpen`: the xterm escape
    // predicate (TERMINAL_ESCAPE_COMMAND_IDS) evaluates this `when` against a
    // synthetic context that sets only `terminalFocus`, so the command must stay
    // enabled there for alt+shift+r to bubble out of a focused terminal. The
    // `terminalOpen` arm keeps it palette-visible when a terminal is open but
    // unfocused.
    when: 'terminalFocus || terminalOpen',
    // Reachable from editable targets so the chord fires while the xterm
    // <textarea> holds focus — that's the in-terminal recovery press.
    editableReachable: true,
    run: (ctx) => {
      const pane = ctx.pane;
      if (!pane) return;
      // Resolve the focused pane's terminal state under the same key the surface
      // mounted it with (see terminalStateKeyForPane), then nudge the active
      // terminal's PTY so the provider redraws. No-op when the pane has no
      // terminal open.
      const state = getExistingThreadTerminalState(
        terminalStateKeyForPane(pane.threadId, pane.paneId),
      );
      const terminalID = state?.activeTerminalID;
      if (!terminalID) return;
      RefreshTerminal(terminalID).catch((err) => {
        console.error('terminal: RefreshTerminal failed', err);
      });
    },
  });

  // Terminal tab management. Each is `editableReachable` and a member of the
  // frontend TERMINAL_ESCAPE_COMMAND_IDS set, so the chord escapes a focused
  // xterm to run here (like terminal.refresh) instead of being encoded to the
  // PTY. The `terminalFocus || terminalOpen` gate mirrors terminal.refresh: the
  // xterm escape predicate evaluates this `when` against a synthetic
  // terminalFocus-only context, so the command must stay enabled there for the
  // chord to bubble out; the `terminalOpen` arm keeps it palette-runnable when a
  // terminal is open but unfocused.
  registerCommand({
    id: 'terminal.newTab',
    label: 'Terminal: New Tab',
    description: 'Open a new terminal tab in the focused terminal.',
    icon: '＋',
    when: 'terminalFocus || terminalOpen',
    editableReachable: true,
    run: (ctx) => {
      const pane = ctx.pane;
      const threadId = pane?.threadId;
      if (!pane || !threadId) return;
      const state = getExistingThreadTerminalState(
        terminalStateKeyForPane(threadId, pane.paneId),
      );
      if (!state) return;
      startTerminal(
        async () => (await OpenTerminal(threadId, new TerminalOpenOptions({ cwd: pane.thread?.workspacePath }))) as TerminalHandle,
        (handle) => {
          if (handle?.summary) state.addTab(handle.summary);
        },
      )
        .then((handle) => {
          const terminalID = handle?.summary?.terminalID;
          // addTab makes the new tab active → the surface remounts
          // TerminalBody; request focus so the cursor lands in the new tab,
          // unless its exit overtook the answer and the tab is gone.
          if (terminalID && state.tabs.some((tab) => tab.terminalID === terminalID)) pane.requestTerminalFocus();
        })
        .catch((err) => {
          console.error('terminal: OpenTerminal (newTab) failed', err);
          addErrorToast(`Could not open terminal: ${userFacingError(err)}`, err);
        });
    },
  });

  registerCommand({
    id: 'terminal.closeTab',
    label: 'Terminal: Close Tab',
    description: 'Close the active terminal tab.',
    icon: '×',
    when: 'terminalFocus || terminalOpen',
    editableReachable: true,
    run: (ctx) => {
      const pane = ctx.pane;
      if (!pane) return;
      const state = getExistingThreadTerminalState(
        terminalStateKeyForPane(pane.threadId, pane.paneId),
      );
      const terminalID = state?.activeTerminalID;
      if (!state || !terminalID) return;
      CloseTerminal(terminalID).catch((err) => {
        console.error('terminal: CloseTerminal (closeTab) failed', err);
      });
      // Collapsing the drawer when the last tab closes is owned by the
      // tabs-length $effect in TerminalSurface, so removeTab is all we do here.
      state.removeTab(terminalID);
      // removeTab promotes a sibling to active (a remount). Request focus so
      // the cursor follows into it; when the last tab closed there is nothing
      // to focus (the surface collapses instead), so skip it.
      if (state.activeTerminalID) pane.requestTerminalFocus();
    },
  });

  registerCommand({
    id: 'terminal.nextTab',
    label: 'Terminal: Next Tab',
    description: 'Switch to the next terminal tab.',
    icon: '›',
    when: 'terminalFocus || terminalOpen',
    editableReachable: true,
    run: (ctx) => switchTerminalTab(ctx, 1),
  });

  registerCommand({
    id: 'terminal.prevTab',
    label: 'Terminal: Previous Tab',
    description: 'Switch to the previous terminal tab.',
    icon: '‹',
    when: 'terminalFocus || terminalOpen',
    editableReachable: true,
    run: (ctx) => switchTerminalTab(ctx, -1),
  });

  // Wipes the active tab's xterm buffer AND scrollback (VS Code's "Terminal:
  // Clear"). Ctrl+L at the shell only clears the visible screen. Frontend-
  // only: nothing is written to the PTY, so it is safe mid-command.
  registerCommand({
    id: 'terminal.clear',
    label: 'Terminal: Clear',
    description: 'Clear the active terminal, scrollback included.',
    icon: '⌧',
    when: 'terminalFocus || terminalOpen',
    editableReachable: true,
    run: (ctx) => {
      const pane = ctx.pane;
      if (!pane) return;
      getExistingThreadTerminalState(
        terminalStateKeyForPane(pane.threadId, pane.paneId),
      )?.clearActive();
    },
  });

  registerCommand({
    id: 'git.commit',
    label: 'Git: Commit All',
    icon: '✓',
    when: 'hasActiveThread && gitOperate',
    run: (ctx) =>
      withActiveThread(ctx, (_t, pane) => {
        openGitDialog(pane.paneId, 'commit');
      }),
  });

  registerCommand({
    id: 'git.push',
    label: 'Git: Push',
    icon: '↑',
    when: 'hasActiveThread && gitOperate',
    run: (ctx) =>
      withWorkspace(ctx, async (workspace) => {
        try {
          const answer = await pushWorkspace(workspace);
          const failure = gitAttemptFailure('push', answer);
          if (!failure) addToast('success', 'Pushed.');
          else addErrorToast(failure.message, failure.error);
        } catch (err) {
          addErrorToast(userFacingError(err), err);
        }
      }),
  });

  registerCommand({
    id: 'git.pull',
    label: 'Git: Pull',
    icon: '↓',
    when: 'hasActiveThread && gitOperate',
    run: (ctx) =>
      withWorkspace(ctx, async (workspace) => {
        try {
          const answer = await pullWorkspace(workspace);
          const failure = gitAttemptFailure('pull', answer);
          if (!failure) addToast('success', 'Pulled.');
          else addErrorToast(failure.message, failure.error);
        } catch (err) {
          addErrorToast(userFacingError(err), err);
        }
      }),
  });

  registerCommand({
    id: 'git.openPR',
    label: 'Git: Open Pull/Merge Request',
    icon: '⇥',
    when: 'hasActiveThread && gitOperate',
    run: (ctx) =>
      withActiveThread(ctx, (_t, pane) => {
        openGitDialog(pane.paneId, 'createPR');
      }),
  });

  // Workflows overlay + `/workflow` composer context. Kept in their own module
  // so this file doesn't grow another surface's worth of registrations.
  registerWorkflowCommands();
  registerPullsCommands();
  registerIssuesCommands();
  registerBrowserCommands();
}

/**
 * `overlayOpen` for the palette's own list: a command picked there runs
 * after the palette closes, so only another overlay above the panes counts.
 */
export function overlayBesidePalette(): boolean {
  return airspaceSurfaces().length > (isPaletteOpen() ? 1 : 0);
}

function documentHasFocus(): boolean {
  return typeof document !== 'undefined' && document.hasFocus();
}

/**
 * Compute the CommandContext the registry expects. Centralised here so the
 * palette and the keybindings dispatcher see an identical view of the app.
 */
export function makeCommandContext(pane: ThreadPane | null, extra: Partial<CommandFlags>): CommandContext {
  const thread = pane?.thread ?? null;
  const overlayOpen = extra.overlayOpen ?? airspaceSurfaces().length > 0;
  const findTarget = paneFindTarget(paneCommandTarget());
  const flags: CommandFlags = {
    paletteOpen: false,
    terminalOpen: pane?.showTerminal ?? false,
    // terminalFocus: THIS pane's xterm has DOM focus, so its keys are the
    // shell's. The pane's terminal focus (getTerminalFocused) includes the
    // terminal's find bar, but keys typed there reach no shell, so a focused
    // bar leaves app chords their usual meaning. With no pane there's no
    // terminal to gate against, so false —
    // never fall through to "any terminal anywhere is focused", which would
    // suppress an unrelated pane's chords. A document without keyboard focus
    // has no focused terminal, whatever DOM focus it kept, and a chord the
    // browser pane's native view replays was typed in the page.
    terminalFocus: pane && !isReplayingBrowserPageChord()
      ? getTerminalFocused(pane.paneId) && !hasPaneFindBarFocus() && documentHasFocus()
      : false,
    approvalPending: pane ? pane.pendingApprovals.length > 0 : false,
    anyModalOpen: false,
    hasActiveThread: thread !== null,
    threadCallable: thread !== null && threadMachineCallable(thread.id, thread.projectId),
    turnActive: getActiveTurn(pane?.threadId ?? null) !== null,
    sendInFlight: isSendInFlight(pane?.threadId ?? null, pane?.sendInFlight ?? false),
    hasPendingPrompt: pane ? pane.pendingApprovals.length > 0 || pane.pendingUserInputs.length > 0 : false,
    canForkActiveThread: !!thread?.sessionRef && providerSupports(thread?.provider, 'fork'),
    // The activate chords are inert while the cursor's row is not rendered
    // in the active sidebar: they would open a thread nobody can see.
    sidebarCursorActive: isSidebarCursorActivatable(),
    jumpModifierHeld: isJumpModifierHeld(),
    anyPickerOpen: false,
    // The settings overlay and the tool panes scope their chords off these.
    // Derived here rather than passed in by App.svelte so every context
    // builder — palette, per-keypress dispatch, tests — sees the same answer
    // as the surface itself, and no caller can forget to supply one
    // (`settings.close` gates on `settingsOpen`, so a missing flag would
    // silently make Esc inert).
    settingsOpen: isSettingsOpen(),
    toolPaneFocused: focusedToolKind() !== null,
    overlayOpen,
    paneFindAvailable: hasPaneFindProvider(findTarget),
    paneFindOpen: isPaneFindOpen(findTarget),
    toolDetailOpen: focusedPaneDetailOpen(),
    workflowsPaneFocused: isWorkflowsPaneFocused(),
    pullsPaneFocused: isPullsPaneFocused(),
    issuesPaneFocused: isIssuesPaneFocused(),
    browserPaneFocused: isBrowserPaneFocused(),
    // The run detail's bare keys act on the pane, so an overlay above it
    // (settings, a dialog) leaves them to the overlay.
    workflowsRunDetail: isWorkflowsPaneFocused() && getWorkflowsOverlayTop().level === 'run' && !overlayOpen,
    compactLayout: isCompactLayout(),
    noPaneTarget: paneCommandTarget() === null,
    browserPaneUnattached: isBrowserPaneUnattached(),
    browserAddressUnavailable: isBrowserAddressUnavailable(),
    browserNoClosedTab: isBrowserClosedTabMissing(),
    // Derived here, not passed in, for the same reason as the overlay flags:
    // the palette, per-keypress dispatch and tests must all see one answer for
    // "was this session granted that".
    accessAdmin: hasScope('access:admin', selectedBackend()),
    // The other three capability flags, on the same terms. A command whose
    // RPCs need one gates on it, so a session without the grant finds the
    // command absent from the palette and its chord falling through rather
    // than a control that reports a refusal after the press.
    //
    // The terminal TAB commands deliberately do NOT gate: their `when` is
    // also evaluated against `TERMINAL_FOCUSED_CTX` (keybindings.svelte.ts),
    // a synthetic context carrying only `terminalFocus`, and every other
    // flag reads false there — a gate would break the xterm escape for
    // everybody. They are unreachable anyway, since a session that cannot
    // open a terminal never has one focused.
    threadsOperate: hasScope('threads:operate', selectedBackend()),
    terminalOperate: hasScope('terminal:operate', selectedBackend()),
    gitOperate: hasScope('git:operate', selectedBackend()),
    trackerRead: isToolAvailable('issues'),
    ...extra,
  };
  return {
    ...flags,
    pane,
    paneId: pane?.paneId ?? null,
    flags,
  } as CommandContext;
}
